package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

// httpBackend is an OpenAI-style POST /v1/audio/speech, as the GPU box's
// tts-server serves it.
type httpBackend struct {
	s      Settings
	base   string
	client *http.Client
}

func newHTTP(s Settings) *httpBackend {
	return &httpBackend{s: s, base: strings.TrimRight(s.URL, "/"), client: &http.Client{Timeout: s.timeout()}}
}

func (h *httpBackend) Name() string     { return "http" }
func (h *httpBackend) Ext() string      { return "wav" }
func (h *httpBackend) Identity() string { return identity(h, h.s) }

// AppliesRate is false: the server's models read at their own pace, so the
// caller speeds the clip up afterwards with atempo, which keeps the pitch.
func (h *httpBackend) AppliesRate() bool { return false }

func (h *httpBackend) Available(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.base+"/health", nil)
	if err != nil {
		return false
	}
	h.auth(req)
	resp, err := h.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func (h *httpBackend) Synth(ctx context.Context, text string) ([]byte, error) {
	// No "speed": the caller applies the rate, and a server that honoured it
	// as well would speed the clip up twice.
	body, err := json.Marshal(map[string]any{
		"model":           h.s.Model,
		"voice":           h.s.Voice,
		"input":           text,
		"response_format": "wav",
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.base+"/v1/audio/speech", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	h.auth(req)
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, short(string(data), 200))
	}
	// A proxy's or framework's error page can come back as 200; cached, it
	// would be a clip that never plays.
	if ct := resp.Header.Get("Content-Type"); !isAudio(ct) {
		return nil, fmt.Errorf("reply is %q, not audio: %s", ct, short(string(data), 200))
	}
	return data, nil
}

// auth adds TTS_API_KEY, for a server that wants one (tts-server with TTS_SERVER_TOKEN).
func (h *httpBackend) auth(req *http.Request) {
	if h.s.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+h.s.APIKey)
	}
}

func isAudio(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && (strings.HasPrefix(mt, "audio/") || mt == "application/octet-stream")
}
