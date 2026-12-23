package beacon

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	DefaultRelayBase = "https://ntfy.sh"
	cipherPrefix     = "LB1:"
)

// Payload is the plaintext endpoint announcement encrypted end-to-end with AES-256-GCM
// before leaving the PC. The public relay never sees the URL, device name, or IP.
type Payload struct {
	URL      string `json:"url"`
	Name     string `json:"name"`
	DeviceID string `json:"deviceId"`
	LanIP    string `json:"lanIp,omitempty"`
	Port     int    `json:"port,omitempty"`
	Provider string `json:"provider,omitempty"`
	TS       int64  `json:"ts"`
}

// TopicName derives a 128-bit unguessable relay topic from (deviceId, remoteToken).
func TopicName(deviceID, token string) string {
	h := sha256.Sum256([]byte("lanbeam-beacon-topic-v1:" + deviceID + ":" + token))
	return "lb1-" + hex.EncodeToString(h[:16])
}

// DeriveKey derives a 256-bit AES-GCM key from (deviceId, remoteToken).
func DeriveKey(deviceID, token string) []byte {
	h := sha256.Sum256([]byte("lanbeam-beacon-key-v1:" + deviceID + ":" + token))
	return h[:]
}

func EncryptPayload(deviceID, token string, p Payload) (string, error) {
	if deviceID == "" || token == "" {
		return "", errors.New("deviceID and token are required")
	}
	if p.TS == 0 {
		p.TS = time.Now().UnixMilli()
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(DeriveKey(deviceID, token))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nonce, nonce, raw, []byte(deviceID))
	return cipherPrefix + base64.RawURLEncoding.EncodeToString(ct), nil
}

func DecryptPayload(deviceID, token, encoded string) (*Payload, error) {
	encoded = strings.TrimSpace(encoded)
	if !strings.HasPrefix(encoded, cipherPrefix) {
		return nil, errors.New("missing LB1 prefix")
	}
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(encoded, cipherPrefix))
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(DeriveKey(deviceID, token))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(data) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("ciphertext too short")
	}
	nonce := data[:gcm.NonceSize()]
	ct := data[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, []byte(deviceID))
	if err != nil {
		return nil, err
	}
	var p Payload
	if err := json.Unmarshal(plain, &p); err != nil {
		return nil, err
	}
	if p.DeviceID != "" && p.DeviceID != deviceID {
		return nil, errors.New("deviceId mismatch")
	}
	return &p, nil
}

// Publish encrypts payload with AES-256-GCM and posts it to the unguessable ntfy topic.
func Publish(ctx context.Context, relayBase, deviceID, token string, p Payload) error {
	if relayBase == "" {
		relayBase = DefaultRelayBase
	}
	encoded, err := EncryptPayload(deviceID, token, p)
	if err != nil {
		return err
	}
	topic := TopicName(deviceID, token)
	endpoint := strings.TrimRight(relayBase, "/") + "/" + topic
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBufferString(encoded))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("User-Agent", "LanBeam-Beacon/1.4")

	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("beacon publish HTTP %d", resp.StatusCode)
	}
	return nil
}

// ResolveLatest polls the ntfy topic, decrypts all valid LB1 messages, and returns the newest Payload.
func ResolveLatest(ctx context.Context, relayBase, deviceID, token string) (*Payload, error) {
	if relayBase == "" {
		relayBase = DefaultRelayBase
	}
	topic := TopicName(deviceID, token)
	endpoint := strings.TrimRight(relayBase, "/") + "/" + topic + "/json?poll=1&since=all"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "LanBeam-Beacon/1.4")

	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("beacon poll HTTP %d", resp.StatusCode)
	}

	var latest *Payload
	sc := bufio.NewScanner(resp.Body)
	buf := make([]byte, 0, 16*1024)
	sc.Buffer(buf, 256*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev struct {
			Event   string `json:"event"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.Event != "message" || !strings.HasPrefix(ev.Message, cipherPrefix) {
			continue
		}
		p, err := DecryptPayload(deviceID, token, ev.Message)
		if err != nil {
			continue
		}
		if latest == nil || p.TS >= latest.TS {
			latest = p
		}
	}
	if latest == nil {
		return nil, errors.New("no valid beacon found")
	}
	return latest, nil
}
