package tts

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// edgeBackend is the Edge browser's read-aloud voices: the same Marek as
// Azure, unofficial and free. The service refuses an address that opens
// connections in bursts, so a video's lines go in batches (SynthBatch).
//
// The protocol follows edge-tts 7.3: one websocket per request, a
// speech.config message, an SSML message, then binary audio frames and
// boundary metadata until turn.end.
type edgeBackend struct {
	s Settings
}

const (
	edgeURL          = "wss://speech.platform.bing.com/consumer/speech/synthesize/readaloud/edge/v1"
	chromiumFull     = "143.0.3650.75"
	chromiumMajor    = "143"
	edgeOutputFormat = "audio-24khz-48kbitrate-mono-mp3"
	edgeMaxTextBytes = 4096
)

// edgeSkew is how far the service's clock is ahead of ours, in nanoseconds;
// the token is time-based, so a 403 is answered by adopting the server's Date.
var edgeSkew atomic.Int64

func newEdge(s Settings) *edgeBackend { return &edgeBackend{s: s} }

func (e *edgeBackend) Name() string                   { return "edge" }
func (e *edgeBackend) Ext() string                    { return "mp3" }
func (e *edgeBackend) AppliesRate() bool              { return true }
func (e *edgeBackend) Available(context.Context) bool { return true }
func (e *edgeBackend) Identity() string               { return identity(e, e.s) }

func (e *edgeBackend) Synth(ctx context.Context, text string) ([]byte, error) {
	escaped := xmlText.Replace(compatible(text))
	if len(escaped) > edgeMaxTextBytes {
		return nil, fmt.Errorf("text of %d bytes is over the service's %d", len(escaped), edgeMaxTextBytes)
	}
	audio, _, err := e.request(ctx, escaped)
	return audio, err
}

// BatchBytes leaves room for escaping under the service's limit; SynthBatch
// stops early if a batch still does not fit.
func (e *edgeBackend) BatchBytes() int { return edgeMaxTextBytes * 3 / 4 }

// SynthBatch reads the texts as one request, a line each, and cuts the reply
// into a clip per text halfway through the pause between them. The service's
// sentence marks say where each text starts and its word marks where it ends.
// It stops before the first text whose sentences do not add up to it (the
// service split or read it differently) or that does not fit the request.
func (e *edgeBackend) SynthBatch(ctx context.Context, texts []string) ([][]byte, error) {
	lines := make([]string, 0, len(texts))
	size := 0
	for _, t := range texts {
		line := xmlText.Replace(compatible(strings.ReplaceAll(t, "\n", " ")))
		if size+len(line)+1 > edgeMaxTextBytes {
			break
		}
		lines = append(lines, line)
		size += len(line) + 1
	}
	if len(lines) == 0 {
		return nil, nil
	}
	audio, marks, err := e.request(ctx, strings.Join(lines, "\n"))
	if err != nil {
		return nil, err
	}
	clips, err := cutMP3(audio, cutTimes(align(texts[:len(lines)], marks)))
	if err != nil {
		// Not worth retrying: the same reply would fail the same way. The
		// lines go alone, and the caller stops batching if it keeps up.
		slog.Warn("edge reply cannot be cut into lines", "err", err)
		return nil, nil
	}
	return clips, nil
}

// request voices escaped SSML text.
func (e *edgeBackend) request(ctx context.Context, escaped string) ([]byte, []mark, error) {
	ctx, cancel := context.WithTimeout(ctx, e.s.timeout())
	defer cancel()
	ssml := "<speak version='1.0' xmlns='http://www.w3.org/2001/10/synthesis' xml:lang='en-US'>" +
		"<voice name='" + edgeVoice(e.s.Voice) + "'>" +
		"<prosody pitch='+0Hz' rate='" + percent(e.s.Rate) + "' volume='+0%'>" +
		escaped + "</prosody></voice></speak>"

	audio, marks, err := e.stream(ctx, ssml)
	var status *statusError
	if errors.As(err, &status) && status.code == http.StatusForbidden && status.date != "" {
		if server, perr := http.ParseTime(status.date); perr == nil {
			edgeSkew.Store(int64(time.Until(server)))
			audio, marks, err = e.stream(ctx, ssml)
		}
	}
	return audio, marks, err
}

type statusError struct {
	code int
	date string
	err  error
}

func (s *statusError) Error() string {
	return fmt.Sprintf("edge handshake: HTTP %d: %v", s.code, s.err)
}

func (e *edgeBackend) stream(ctx context.Context, ssml string) ([]byte, []mark, error) {
	now := time.Now().Add(time.Duration(edgeSkew.Load()))
	// The "2-" version prefix announces the v2 token.
	u := fmt.Sprintf("%s?TrustedClientToken=%s&ConnectionId=%s&Sec-MS-GEC=%s&Sec-MS-GEC-Version=2-%s",
		edgeURL, trustedClientToken, randomHex(), secMSGEC(now.Unix()), chromiumFull)

	h := http.Header{}
	h.Set("Pragma", "no-cache")
	h.Set("Cache-Control", "no-cache")
	h.Set("Origin", "chrome-extension://jdiccldimpdaibmpdkjnbmckianbfold")
	h.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36"+
		" (KHTML, like Gecko) Chrome/"+chromiumMajor+".0.0.0 Safari/537.36 Edg/"+chromiumMajor+".0.0.0")
	h.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	h.Set("Accept-Language", "en-US,en;q=0.9")
	h.Set("Cookie", "muid="+strings.ToUpper(randomHex())+";")

	conn, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		// Dial errors quote the whole URL (as https://); its query holds the client token
		// and the time-based Sec-MS-GEC, which have no place in logs.
		err = errors.New(edgeQuery.ReplaceAllString(err.Error(), ""))
		if resp != nil {
			return nil, nil, &statusError{code: resp.StatusCode, date: resp.Header.Get("Date"), err: err}
		}
		return nil, nil, fmt.Errorf("edge connect: %w", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	stamp := time.Now().UTC().Format("Mon Jan 02 2006 15:04:05 GMT+0000 (Coordinated Universal Time)")
	config := "X-Timestamp:" + stamp + "\r\n" +
		"Content-Type:application/json; charset=utf-8\r\n" +
		"Path:speech.config\r\n\r\n" +
		`{"context":{"synthesis":{"audio":{"metadataoptions":{` +
		`"sentenceBoundaryEnabled":"true","wordBoundaryEnabled":"true"},` +
		`"outputFormat":"` + edgeOutputFormat + `"}}}}` + "\r\n"
	if err := conn.Write(ctx, websocket.MessageText, []byte(config)); err != nil {
		return nil, nil, fmt.Errorf("edge speech.config: %w", err)
	}
	// The trailing Z after a full date string is what Edge itself sends.
	request := "X-RequestId:" + randomHex() + "\r\n" +
		"Content-Type:application/ssml+xml\r\n" +
		"X-Timestamp:" + stamp + "Z\r\n" +
		"Path:ssml\r\n\r\n" + ssml
	if err := conn.Write(ctx, websocket.MessageText, []byte(request)); err != nil {
		return nil, nil, fmt.Errorf("edge ssml: %w", err)
	}

	var audio bytes.Buffer
	var marks []mark
	for {
		typ, msg, err := conn.Read(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("edge read: %w", err)
		}
		switch typ {
		case websocket.MessageText:
			head, body, _ := bytes.Cut(msg, []byte("\r\n\r\n"))
			switch path := header(head, "Path"); path {
			case "turn.end":
				if audio.Len() == 0 {
					return nil, nil, errors.New("edge: no audio received; check the voice name")
				}
				_ = conn.Close(websocket.StatusNormalClosure, "")
				return audio.Bytes(), marks, nil
			case "audio.metadata":
				// Only batches need the marks, and a batch missing some
				// fails its alignment checks instead of cutting wrong.
				m, err := parseMarks(body)
				if err != nil {
					slog.Debug("edge metadata skipped", "err", err)
				}
				marks = append(marks, m...)
			case "turn.start", "response":
			default:
				return nil, nil, fmt.Errorf("edge: unknown message path %q", path)
			}
		case websocket.MessageBinary:
			if len(msg) < 2 {
				return nil, nil, errors.New("edge: binary message without a header length")
			}
			n := int(binary.BigEndian.Uint16(msg))
			if 2+n > len(msg) {
				return nil, nil, errors.New("edge: binary header longer than the message")
			}
			head, data := msg[2:2+n], msg[2+n:]
			if p := header(head, "Path"); p != "audio" {
				return nil, nil, fmt.Errorf("edge: binary message for path %q", p)
			}
			// The stream ends with an empty frame that has no Content-Type.
			switch ct := header(head, "Content-Type"); {
			case ct == "" && len(data) == 0:
			case ct != "audio/mpeg":
				return nil, nil, fmt.Errorf("edge: unexpected audio content type %q", ct)
			case len(data) == 0:
				return nil, nil, errors.New("edge: audio frame without data")
			default:
				audio.Write(data)
			}
		}
	}
}

// header finds one "Key:value" line in a message's header block.
func header(head []byte, key string) string {
	for line := range strings.SplitSeq(string(head), "\r\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok && k == key {
			return v
		}
	}
	return ""
}

var shortVoice = regexp.MustCompile(`^([a-z]{2,})-([A-Z]{2,})-(.+Neural)$`)

// edgeVoice spells a voice the long way Edge does:
// pl-PL-MarekNeural -> "Microsoft Server Speech Text to Speech Voice (pl-PL, MarekNeural)".
func edgeVoice(v string) string {
	m := shortVoice.FindStringSubmatch(v)
	if m == nil {
		return v
	}
	lang, region, name := m[1], m[2], m[3]
	if prefix, rest, ok := strings.Cut(name, "-"); ok {
		region, name = region+"-"+prefix, rest
	}
	return "Microsoft Server Speech Text to Speech Voice (" + lang + "-" + region + ", " + name + ")"
}

// compatible blanks the control characters the service rejects, vertical tab
// among them.
func compatible(s string) string {
	return strings.Map(func(r rune) rune {
		if r <= 8 || r == 11 || r == 12 || (r >= 14 && r <= 31) {
			return ' '
		}
		return r
	}, s)
}

func randomHex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// edgeQuery matches the query string of a read-aloud URL inside an error text.
var edgeQuery = regexp.MustCompile(`\?TrustedClientToken=[^"\s]*`)
