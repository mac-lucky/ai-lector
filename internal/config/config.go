// Package config reads settings from the environment, forgivingly: a bad
// value is reported by name and replaced with its default, so a typo in one
// tunable does not stop the daemon.
package config

import (
	"log/slog"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/robfig/cron/v3"

	"github.com/mac-lucky/ai-lektor/internal/lang"
)

// DefaultCron runs the library pass at 01:00 every night.
const DefaultCron = "0 1 * * *"

// DefaultMinSyncScore is the lowest syncer score a subtitle may have and
// still be voiced. Calibrated on real episodes: another video's subtitle
// scores 0 to 0.1, a correct one 2.5 to 12.
const DefaultMinSyncScore = 1.5

// Backends and OutputModes are the accepted TTS_BACKEND and OUTPUT_MODE values.
var (
	Backends    = []string{"http", "edge", "azure"}
	OutputModes = []string{"sidecar", "remux"}
)

// Config holds every setting; env names are in the README.
type Config struct {
	// Language voiced, a key of lang.Table; "" is lang.Default. Read it through Lang.
	Language string

	LibraryDirs  []string
	StateDir     string
	WorkDir      string
	CronSchedule string
	RunNow       bool
	RunDeadline  int // seconds, 0 disables
	// Videos voiced at once, so one's synthesis overlaps another's sync and mix.
	VideoConcurrency int

	// Text to speech. "http" is the OpenAI-style /v1/audio/speech endpoint the
	// GPU box serves; "edge" and "azure" are Microsoft's neural voices.
	TTSBackend     string
	TTSURL         string
	TTSAPIKey      string // bearer token for TTS_URL, when its server wants one
	TTSModel       string
	TTSVoice       string
	TTSRate        float64 // speaking rate; a lektor reads faster than a TTS default
	TTSConcurrency int
	TTSTimeout     int // seconds per request
	AzureRegion    string
	AzureKey       string

	// Optional OpenAI-compatible chat endpoint for reading-aloud rewrites.
	LLMURL   string
	LLMModel string
	LLMKey   string

	// Optional Radarr and Sonarr, asked which titles were made in Language.
	RadarrURL string
	RadarrKey string
	SonarrURL string
	SonarrKey string

	// Lektor sound.
	DuckGain   float64
	Ramp       float64
	VoiceLag   float64
	MaxLag     float64
	MaxTempo   float64
	VoiceLevel float64 // voice RMS when the original has no speech to match

	Sync         bool
	MinSyncScore float64
	OutputMode   string // "sidecar" or "remux"
	KeepWork     bool
}

// FromEnv reads the environment.
func FromEnv() Config {
	language := envChoice("LANGUAGE", lang.Default, lang.Codes())
	return Config{
		Language: language,

		LibraryDirs:      envList("LIBRARY_DIRS", []string{"/library/movies", "/library/tv"}),
		StateDir:         envString("STATE_DIR", "/state"),
		WorkDir:          envString("WORK_DIR", "/tmp/ai-lektor"),
		CronSchedule:     envCron("CRON_SCHEDULE", DefaultCron),
		RunNow:           envBool("RUN_NOW", false),
		RunDeadline:      envInt("RUN_DEADLINE", 25200, 0),
		VideoConcurrency: envInt("VIDEO_CONCURRENCY", 2, 1),

		TTSBackend:     envChoice("TTS_BACKEND", "http", Backends),
		TTSURL:         strings.TrimRight(envString("TTS_URL", ""), "/"),
		TTSAPIKey:      envSecret("TTS_API_KEY"),
		TTSModel:       envString("TTS_MODEL", ""),
		TTSVoice:       envString("TTS_VOICE", lang.Get(language).Voice),
		TTSRate:        envFloat("TTS_RATE", 1.0, 0.5, 2.0),
		TTSConcurrency: envInt("TTS_CONCURRENCY", 4, 1),
		TTSTimeout:     envInt("TTS_TIMEOUT", 120, 1),
		AzureRegion:    envString("AZURE_SPEECH_REGION", ""),
		AzureKey:       envSecret("AZURE_SPEECH_KEY"),

		LLMURL:   strings.TrimRight(envString("LLM_URL", ""), "/"),
		LLMModel: envString("LLM_MODEL", ""),
		LLMKey:   envSecret("LLM_API_KEY"),

		RadarrURL: strings.TrimRight(envString("RADARR_URL", ""), "/"),
		RadarrKey: envSecret("RADARR_API_KEY"),
		SonarrURL: strings.TrimRight(envString("SONARR_URL", ""), "/"),
		SonarrKey: envSecret("SONARR_API_KEY"),

		DuckGain:   envFloat("DUCK_GAIN", 0.3, 0, 1),
		Ramp:       envFloat("DUCK_RAMP", 0.15, 0, 2),
		VoiceLag:   envFloat("VOICE_LAG", 0.35, 0, 2),
		MaxLag:     envFloat("MAX_LAG", 1.5, 0, 10),
		MaxTempo:   envFloat("MAX_TEMPO", 1.15, 1, 2),
		VoiceLevel: envFloat("VOICE_LEVEL", 0.12, 0.01, 1),

		Sync:         envBool("SYNC", true),
		MinSyncScore: envFloat("MIN_SYNC_SCORE", DefaultMinSyncScore, 0, math.Inf(1)),
		OutputMode:   envChoice("OUTPUT_MODE", "sidecar", OutputModes),
		KeepWork:     envBool("KEEP_WORK", false),
	}
}

// Lang is the language voiced.
func (c Config) Lang() lang.Language { return lang.Get(c.Language) }

// LogLevel reads LOG_LEVEL (DEBUG, INFO, WARNING or ERROR), INFO when unset or unknown.
func LogLevel() slog.Level {
	switch strings.ToUpper(strings.TrimSpace(os.Getenv("LOG_LEVEL"))) {
	case "DEBUG":
		return slog.LevelDebug
	case "WARN", "WARNING":
		return slog.LevelWarn
	case "ERROR", "CRITICAL":
		return slog.LevelError
	}
	return slog.LevelInfo
}

func envString(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func envInt(name string, def, minimum int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	value := def
	if raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			slog.Warn("not a whole number, using the default", "env", name, "value", raw, "default", def)
		} else {
			value = v
		}
	}
	if value < minimum {
		slog.Warn("below the minimum, using the minimum", "env", name, "value", value, "minimum", minimum)
		value = minimum
	}
	return value
}

func envFloat(name string, def, minimum, maximum float64) float64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) {
		slog.Warn("not a number, using the default", "env", name, "value", raw, "default", def)
		return def
	}
	if v < minimum || v > maximum {
		slog.Warn("out of range, using the default", "env", name, "value", v, "minimum", minimum, "maximum", maximum, "default", def)
		return def
	}
	return v
}

func envChoice(name, def string, choices []string) string {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	if v == "" {
		return def
	}
	if slices.Contains(choices, v) {
		return v
	}
	slog.Warn("not one of "+strings.Join(choices, ", ")+", using the default", "env", name, "value", v, "default", def)
	return def
}

func envBool(name string, def bool) bool {
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv(name))); v {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		slog.Warn("not true or false, using the default", "env", name, "value", v, "default", def)
		return def
	}
}

func envCron(name, def string) string {
	v := envString(name, def)
	if _, err := cron.ParseStandard(v); err != nil {
		slog.Warn("not a cron expression, using the default", "env", name, "value", v, "default", def, "err", err)
		return def
	}
	return v
}

// envSecret reads NAME_FILE when set, else NAME. The file form keeps the
// value out of the container's environment, so `docker inspect` and a
// printed compose config do not show it.
func envSecret(name string) string {
	if path := strings.TrimSpace(os.Getenv(name + "_FILE")); path != "" {
		data, err := os.ReadFile(path) // #nosec G304 G703 -- the operator names the file
		if err == nil {
			return strings.TrimSpace(string(data))
		}
		slog.Warn("secret file could not be read, using the plain variable", "env", name+"_FILE", "err", err)
	}
	return strings.TrimSpace(os.Getenv(name))
}

func envList(name string, def []string) []string {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	var out []string
	for p := range strings.SplitSeq(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return def
	}
	return out
}
