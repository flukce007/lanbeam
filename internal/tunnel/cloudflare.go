package tunnel

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	StateStopped  = "stopped"
	StateStarting = "starting"
	StateRunning  = "running"
	StateError    = "error"

	cloudflaredWinDownloadURL = "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-windows-amd64.exe"
)

var tryCloudflareRe = regexp.MustCompile(`https://[a-zA-Z0-9-]+\.trycloudflare\.com`)

type Status struct {
	State      string `json:"state"`
	URL        string `json:"url,omitempty"`
	Error      string `json:"error,omitempty"`
	Installed  bool   `json:"installed"`
	BinaryPath string `json:"binaryPath,omitempty"`
	StartedAt  int64  `json:"startedAt,omitempty"`
}

type Manager struct {
	mu       sync.Mutex
	binDir   string
	cmd      *exec.Cmd
	cancel   context.CancelFunc
	status   Status
	onChange func(Status)
}

func NewManager(binDir string) *Manager {
	m := &Manager{
		binDir: binDir,
		status: Status{State: StateStopped},
	}
	m.refreshBinaryLocked()
	return m
}

func (m *Manager) SetOnChange(fn func(Status)) {
	m.mu.Lock()
	m.onChange = fn
	m.mu.Unlock()
}

func (m *Manager) findBinary() string {
	if m.binDir != "" {
		local := filepath.Join(m.binDir, "cloudflared.exe")
		if st, err := os.Stat(local); err == nil && !st.IsDir() && st.Size() > 1<<20 {
			return local
		}
	}
	if p, err := exec.LookPath("cloudflared"); err == nil {
		return p
	}
	return ""
}

func (m *Manager) refreshBinaryLocked() {
	bin := m.findBinary()
	m.status.Installed = bin != ""
	m.status.BinaryPath = bin
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshBinaryLocked()
	return m.status
}

func (m *Manager) ActiveURL() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.status.State == StateRunning {
		return m.status.URL
	}
	return ""
}

func (m *Manager) emit(st Status) {
	m.mu.Lock()
	fn := m.onChange
	m.mu.Unlock()
	if fn != nil {
		fn(st)
	}
}

// ParseTunnelURL extracts a valid trycloudflare.com HTTPS URL from a cloudflared log line.
func ParseTunnelURL(line string) string {
	loc := tryCloudflareRe.FindStringIndex(line)
	if loc == nil {
		return ""
	}
	// Reject spoofed suffix domains like https://evil.trycloudflare.com.attacker.org
	if loc[1] < len(line) {
		next := line[loc[1]]
		if next == '.' || (next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z') || (next >= '0' && next <= '9') || next == '-' {
			return ""
		}
	}
	return line[loc[0]:loc[1]]
}

// EnsureInstalled downloads official cloudflared-windows-amd64.exe beside lanbeam.exe if missing.
func (m *Manager) EnsureInstalled(ctx context.Context) (string, error) {
	m.mu.Lock()
	if bin := m.findBinary(); bin != "" {
		m.refreshBinaryLocked()
		m.mu.Unlock()
		return bin, nil
	}
	dir := m.binDir
	m.mu.Unlock()

	if dir == "" {
		return "", errors.New("binary directory is not configured")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	target := filepath.Join(dir, "cloudflared.exe")
	tmp := target + ".download"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cloudflaredWinDownloadURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "LanBeam-Cloudflared-Installer")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download cloudflared: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download cloudflared HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return "", err
	}
	n, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil || n < 5<<20 {
		_ = os.Remove(tmp)
		if copyErr != nil {
			return "", copyErr
		}
		return "", fmt.Errorf("downloaded cloudflared incomplete (%d bytes)", n)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}

	m.mu.Lock()
	m.refreshBinaryLocked()
	st := m.status
	m.mu.Unlock()
	m.emit(st)
	return target, nil
}

// Start launches cloudflared Quick Tunnel pointing to http://127.0.0.1:<localPort> and waits for the public HTTPS URL.
func (m *Manager) Start(ctx context.Context, localPort int) (Status, error) {
	if localPort <= 0 {
		return m.Status(), errors.New("invalid local port")
	}

	m.mu.Lock()
	if m.status.State == StateRunning && m.status.URL != "" && m.cmd != nil {
		st := m.status
		m.mu.Unlock()
		return st, nil
	}
	if m.status.State == StateStarting {
		st := m.status
		m.mu.Unlock()
		return st, errors.New("tunnel is already starting")
	}
	bin := m.findBinary()
	if bin == "" {
		m.refreshBinaryLocked()
		m.status.State = StateError
		m.status.Error = "ยังไม่ได้ติดตั้ง cloudflared.exe"
		st := m.status
		m.mu.Unlock()
		m.emit(st)
		return st, errors.New("cloudflared.exe not found")
	}

	procCtx, cancel := context.WithCancel(context.Background())
	// Use --protocol http2 for reliable traversal on Thai home ISPs where UDP QUIC may be throttled or dropped.
	cmd := exec.CommandContext(
		procCtx,
		bin,
		"tunnel",
		"--no-autoupdate",
		"--protocol", "http2",
		"--url", fmt.Sprintf("http://127.0.0.1:%d", localPort),
	)
	hideWindowAttr(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		m.mu.Unlock()
		return m.Status(), err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		m.mu.Unlock()
		return m.Status(), err
	}

	if err := cmd.Start(); err != nil {
		cancel()
		m.status.State = StateError
		m.status.Error = err.Error()
		st := m.status
		m.mu.Unlock()
		m.emit(st)
		return st, err
	}

	m.cmd = cmd
	m.cancel = cancel
	m.status = Status{
		State:      StateStarting,
		Installed:  true,
		BinaryPath: bin,
	}
	startingStatus := m.status
	m.mu.Unlock()
	m.emit(startingStatus)

	urlCh := make(chan string, 1)
	errCh := make(chan error, 1)
	var lastLinesMu sync.Mutex
	var lastErrLine string

	scanPipe := func(r io.Reader) {
		sc := bufio.NewScanner(r)
		buf := make([]byte, 0, 64*1024)
		sc.Buffer(buf, 512*1024)
		for sc.Scan() {
			line := sc.Text()
			if u := ParseTunnelURL(line); u != "" {
				select {
				case urlCh <- u:
				default:
				}
			}
			low := strings.ToLower(line)
			if strings.Contains(low, "err") || strings.Contains(low, "failed") {
				lastLinesMu.Lock()
				lastErrLine = strings.TrimSpace(line)
				lastLinesMu.Unlock()
			}
		}
	}

	go scanPipe(stdout)
	go scanPipe(stderr)

	go func() {
		waitErr := cmd.Wait()
		select {
		case errCh <- waitErr:
		default:
		}
		m.mu.Lock()
		if m.cmd == cmd {
			m.cmd = nil
			m.cancel = nil
			if m.status.State == StateRunning || m.status.State == StateStarting {
				m.status.State = StateStopped
				m.status.URL = ""
				if waitErr != nil && procCtx.Err() == nil {
					m.status.State = StateError
					lastLinesMu.Lock()
					msg := lastErrLine
					lastLinesMu.Unlock()
					if msg == "" {
						msg = waitErr.Error()
					}
					m.status.Error = msg
				}
			}
			st := m.status
			m.mu.Unlock()
			m.emit(st)
			return
		}
		m.mu.Unlock()
	}()

	waitCtx, waitCancel := context.WithTimeout(ctx, 25*time.Second)
	defer waitCancel()

	select {
	case publicURL := <-urlCh:
		m.mu.Lock()
		if m.cmd == cmd {
			m.status.State = StateRunning
			m.status.URL = publicURL
			m.status.Error = ""
			m.status.StartedAt = time.Now().UnixMilli()
		}
		st := m.status
		m.mu.Unlock()
		m.emit(st)
		return st, nil

	case werr := <-errCh:
		lastLinesMu.Lock()
		msg := lastErrLine
		lastLinesMu.Unlock()
		if msg == "" && werr != nil {
			msg = werr.Error()
		}
		if msg == "" {
			msg = "cloudflared exited before publishing tunnel URL"
		}
		m.mu.Lock()
		m.status.State = StateError
		m.status.URL = ""
		m.status.Error = msg
		st := m.status
		m.mu.Unlock()
		m.emit(st)
		return st, errors.New(msg)

	case <-waitCtx.Done():
		m.Stop()
		m.mu.Lock()
		m.status.State = StateError
		m.status.Error = "หมดเวลารอ Cloudflare Tunnel URL (25s)"
		st := m.status
		m.mu.Unlock()
		m.emit(st)
		return st, errors.New("timeout waiting for Cloudflare Quick Tunnel URL")
	}
}

func (m *Manager) Stop() Status {
	m.mu.Lock()
	cancel := m.cancel
	cmd := m.cmd
	m.cancel = nil
	m.cmd = nil
	m.status.State = StateStopped
	m.status.URL = ""
	m.status.Error = ""
	m.status.StartedAt = 0
	m.refreshBinaryLocked()
	st := m.status
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	m.emit(st)
	return st
}
