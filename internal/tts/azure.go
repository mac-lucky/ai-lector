package tts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// azureBackend is Azure AI Speech REST: the official route to the Marek and Zofia voices.
type azureBackend struct {
	s        Settings
	endpoint string
	client   *http.Client
}

func newAzure(s Settings) *azureBackend {
	return &azureBackend{
		s:        s,
		endpoint: fmt.Sprintf("https://%s.tts.speech.microsoft.com/cognitiveservices/v1", s.AzureRegion),
		client:   &http.Client{Timeout: s.timeout()},
	}
}

func (a *azureBackend) Name() string      { return "azure" }
func (a *azureBackend) Ext() string       { return "wav" }
func (a *azureBackend) AppliesRate() bool { return true }
func (a *azureBackend) Identity() string  { return identity(a, a.s) }

func (a *azureBackend) Available(context.Context) bool {
	return a.s.AzureRegion != "" && a.s.AzureKey != ""
}

func (a *azureBackend) Synth(ctx context.Context, text string) ([]byte, error) {
	ssml := "<speak version='1.0' xml:lang='" + locale(a.s.Voice) + "'>" +
		"<voice name='" + a.s.Voice + "'><prosody rate='" + percent(a.s.Rate) + "'>" +
		xmlText.Replace(text) + "</prosody></voice></speak>"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint, strings.NewReader(ssml))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Ocp-Apim-Subscription-Key", a.s.AzureKey)
	req.Header.Set("Content-Type", "application/ssml+xml")
	req.Header.Set("X-Microsoft-OutputFormat", "riff-24khz-16bit-mono-pcm")
	req.Header.Set("User-Agent", "ai-lector")
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return nil, &retryAfterError{errors.New("rate limited"), retryAfter(resp.Header)}
	case http.StatusServiceUnavailable:
		return nil, &retryAfterError{errors.New("HTTP 503"), retryAfter(resp.Header)}
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return data, nil
}

// locale is the language and region of an Azure voice name
// (pl-PL-MarekNeural -> pl-PL); en-US, which leaves it to the voice, otherwise.
func locale(voice string) string {
	if p := strings.SplitN(voice, "-", 3); len(p) == 3 && p[0] != "" && p[1] != "" {
		return p[0] + "-" + p[1]
	}
	return "en-US"
}
