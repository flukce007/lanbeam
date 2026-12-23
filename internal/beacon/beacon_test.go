package beacon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEncryptDecryptAndTamperResistance(t *testing.T) {
	devID := "pc-001122334455"
	tok := "LB-AABBCCDD1122"

	topic := TopicName(devID, tok)
	if !strings.HasPrefix(topic, "lb1-") || len(topic) != 36 {
		t.Fatalf("unexpected topic format: %s", topic)
	}

	in := Payload{
		URL:      "https://example-fast-beam.trycloudflare.com",
		Name:     "WORKSTATION",
		DeviceID: devID,
		LanIP:    "192.0.2.10",
		Port:     8765,
		Provider: "Cloudflare",
		TS:       1798005434000,
	}

	enc, err := EncryptPayload(devID, tok, in)
	if err != nil {
		t.Fatalf("EncryptPayload: %v", err)
	}
	if strings.Contains(enc, "trycloudflare") || strings.Contains(enc, "WORKSTATION") {
		t.Fatal("plaintext leaked into encrypted beacon!")
	}

	out, err := DecryptPayload(devID, tok, enc)
	if err != nil {
		t.Fatalf("DecryptPayload: %v", err)
	}
	if out.URL != in.URL || out.Name != in.Name || out.TS != in.TS {
		t.Fatalf("mismatch after decrypt: %+v vs %+v", out, in)
	}

	// Wrong token MUST fail GCM authentication
	if _, err := DecryptPayload(devID, "LB-WRONGTOKEN", enc); err == nil {
		t.Fatal("expected decrypt failure with wrong token")
	}
	// Wrong deviceId (AAD mismatch) MUST fail GCM authentication
	if _, err := DecryptPayload("pc-other", tok, enc); err == nil {
		t.Fatal("expected decrypt failure with wrong deviceId AAD")
	}
	// Tampered ciphertext MUST fail
	tampered := enc[:len(enc)-2] + "AA"
	if tampered == enc {
		tampered = enc[:len(enc)-2] + "BB"
	}
	if _, err := DecryptPayload(devID, tok, tampered); err == nil {
		t.Fatal("expected decrypt failure on tampered ciphertext")
	}
}

func TestPublishAndResolveLatestMockRelay(t *testing.T) {
	var stored []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			buf := make([]byte, 4096)
			n, _ := r.Body.Read(buf)
			stored = append(stored, string(buf[:n]))
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodGet {
			for _, m := range stored {
				b, _ := json.Marshal(map[string]any{"event": "message", "message": m})
				_, _ = w.Write(append(b, '\n'))
			}
			return
		}
	}))
	defer ts.Close()

	devID := "pc-test123"
	tok := "LB-TESTTOKEN12"
	ctx := context.Background()

	// Publish older URL, then newer URL, plus junk noise
	if err := Publish(ctx, ts.URL, devID, tok, Payload{
		URL: "https://old-one.trycloudflare.com", DeviceID: devID, TS: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	stored = append(stored, "not-valid-noise")
	if err := Publish(ctx, ts.URL, devID, tok, Payload{
		URL: "https://new-two.trycloudflare.com", DeviceID: devID, Name: "WORKSTATION", TS: 2000,
	}); err != nil {
		t.Fatal(err)
	}

	got, err := ResolveLatest(ctx, ts.URL, devID, tok)
	if err != nil {
		t.Fatalf("ResolveLatest: %v", err)
	}
	if got.URL != "https://new-two.trycloudflare.com" || got.TS != 2000 {
		t.Fatalf("expected newest URL, got %+v", got)
	}
}
