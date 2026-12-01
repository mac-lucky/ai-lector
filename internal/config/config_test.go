package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// clearEnv blanks every variable FromEnv reads, so the host's environment
// cannot leak into a test.
func clearEnv(t *testing.T) {
	for _, name := range []string{
		"LANGUAGE", "LIBRARY_DIRS", "STATE_DIR", "WORK_DIR", "CRON_SCHEDULE", "RUN_NOW", "RUN_DEADLINE", "VIDEO_CONCURRENCY",
		"TTS_BACKEND", "TTS_URL", "TTS_API_KEY", "TTS_API_KEY_FILE", "TTS_MODEL", "TTS_VOICE", "TTS_RATE", "TTS_CONCURRENCY", "TTS_TIMEOUT",
		"AZURE_SPEECH_REGION", "AZURE_SPEECH_KEY", "AZURE_SPEECH_KEY_FILE",
		"LLM_URL", "LLM_MODEL", "LLM_API_KEY", "LLM_API_KEY_FILE",
		"DUCK_GAIN", "DUCK_RAMP", "VOICE_LAG", "MAX_LAG", "MAX_TEMPO", "VOICE_LEVEL",
		"SYNC", "MIN_SYNC_SCORE", "OUTPUT_MODE", "KEEP_WORK", "LOG_LEVEL",
	} {
		t.Setenv(name, "")
	}
}

func TestDefaults(t *testing.T) {
	clearEnv(t)
	c := FromEnv()
	if !slices.Equal(c.LibraryDirs, []string{"/library/movies", "/library/tv"}) {
		t.Errorf("LibraryDirs = %v", c.LibraryDirs)
	}
	if c.StateDir != "/state" || c.WorkDir != "/tmp/ai-lektor" || c.CronSchedule != DefaultCron {
		t.Errorf("dirs/cron = %q %q %q", c.StateDir, c.WorkDir, c.CronSchedule)
	}
	if c.Language != "pl" || c.Lang().Tag != "pol" {
		t.Errorf("language = %q %q", c.Language, c.Lang().Tag)
	}
	if c.RunNow || c.RunDeadline != 25200 || c.TTSBackend != "http" || c.TTSVoice != "pl-PL-MarekNeural" {
		t.Errorf("run/tts = %v %d %q %q", c.RunNow, c.RunDeadline, c.TTSBackend, c.TTSVoice)
	}
	if c.TTSRate != 1 || c.TTSConcurrency != 4 || c.TTSTimeout != 120 || c.VideoConcurrency != 2 {
		t.Errorf("tts numbers = %v %d %d %d", c.TTSRate, c.TTSConcurrency, c.TTSTimeout, c.VideoConcurrency)
	}
	if c.DuckGain != 0.3 || c.Ramp != 0.15 || c.VoiceLag != 0.35 || c.MaxLag != 1.5 || c.MaxTempo != 1.15 || c.VoiceLevel != 0.12 {
		t.Errorf("sound = %+v", c)
	}
	if !c.Sync || c.MinSyncScore != DefaultMinSyncScore || c.OutputMode != "sidecar" || c.KeepWork {
		t.Errorf("gates = %v %v %q %v", c.Sync, c.MinSyncScore, c.OutputMode, c.KeepWork)
	}
}

func TestParsesValues(t *testing.T) {
	clearEnv(t)
	t.Setenv("LIBRARY_DIRS", " /a , ,/b ")
	t.Setenv("CRON_SCHEDULE", "30 2 * * 1-5")
	t.Setenv("RUN_NOW", "yes")
	t.Setenv("TTS_BACKEND", " Azure ")
	t.Setenv("TTS_URL", "http://gpu:8095/")
	t.Setenv("TTS_RATE", "1.25")
	t.Setenv("TTS_CONCURRENCY", "8")
	t.Setenv("MAX_TEMPO", "1.3")
	t.Setenv("SYNC", "off")
	t.Setenv("MIN_SYNC_SCORE", "0.4")
	t.Setenv("OUTPUT_MODE", "remux")
	t.Setenv("LLM_URL", "http://llm/v1/")
	c := FromEnv()
	if !slices.Equal(c.LibraryDirs, []string{"/a", "/b"}) {
		t.Errorf("LibraryDirs = %v", c.LibraryDirs)
	}
	if c.CronSchedule != "30 2 * * 1-5" || !c.RunNow || c.TTSBackend != "azure" {
		t.Errorf("got %q %v %q", c.CronSchedule, c.RunNow, c.TTSBackend)
	}
	if c.TTSURL != "http://gpu:8095" || c.LLMURL != "http://llm/v1" {
		t.Errorf("trailing slash kept: %q %q", c.TTSURL, c.LLMURL)
	}
	if c.TTSRate != 1.25 || c.TTSConcurrency != 8 || c.MaxTempo != 1.3 {
		t.Errorf("numbers = %v %d %v", c.TTSRate, c.TTSConcurrency, c.MaxTempo)
	}
	if c.Sync || c.MinSyncScore != 0.4 || c.OutputMode != "remux" {
		t.Errorf("gates = %v %v %q", c.Sync, c.MinSyncScore, c.OutputMode)
	}
}

func TestBadValuesFallBack(t *testing.T) {
	clearEnv(t)
	t.Setenv("CRON_SCHEDULE", "every night")
	t.Setenv("RUN_DEADLINE", "-5")
	t.Setenv("TTS_BACKEND", "festival")
	t.Setenv("TTS_RATE", "fast")
	t.Setenv("TTS_CONCURRENCY", "0")
	t.Setenv("TTS_TIMEOUT", "1.5")
	t.Setenv("DUCK_GAIN", "1.5")
	t.Setenv("MAX_TEMPO", "NaN")
	t.Setenv("SYNC", "maybe")
	t.Setenv("OUTPUT_MODE", "inplace")
	t.Setenv("LANGUAGE", "klingon")
	c := FromEnv()
	if c.CronSchedule != DefaultCron || c.TTSBackend != "http" || c.OutputMode != "sidecar" || c.Language != "pl" {
		t.Errorf("choices = %q %q %q", c.CronSchedule, c.TTSBackend, c.OutputMode)
	}
	// Whole numbers below their minimum are raised to it, as before.
	if c.RunDeadline != 0 || c.TTSConcurrency != 1 || c.TTSTimeout != 120 {
		t.Errorf("ints = %d %d %d", c.RunDeadline, c.TTSConcurrency, c.TTSTimeout)
	}
	if c.TTSRate != 1 || c.DuckGain != 0.3 || c.MaxTempo != 1.15 || !c.Sync {
		t.Errorf("floats/bool = %v %v %v %v", c.TTSRate, c.DuckGain, c.MaxTempo, c.Sync)
	}
}

func TestSecretFromFile(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AZURE_SPEECH_KEY", "from-env")
	t.Setenv("AZURE_SPEECH_KEY_FILE", path)
	t.Setenv("LLM_API_KEY", "plain")
	t.Setenv("LLM_API_KEY_FILE", filepath.Join(t.TempDir(), "missing"))
	c := FromEnv()
	if c.AzureKey != "from-file" {
		t.Errorf("AzureKey = %q, want the file's content", c.AzureKey)
	}
	if c.LLMKey != "plain" {
		t.Errorf("LLMKey = %q, want the variable when the file is missing", c.LLMKey)
	}
}

func TestLogLevel(t *testing.T) {
	for raw, want := range map[string]slog.Level{
		"": slog.LevelInfo, "debug": slog.LevelDebug, "WARNING": slog.LevelWarn, "error": slog.LevelError, "loud": slog.LevelInfo,
	} {
		t.Setenv("LOG_LEVEL", raw)
		if got := LogLevel(); got != want {
			t.Errorf("LOG_LEVEL=%q: %v, want %v", raw, got, want)
		}
	}
}

// TestLanguagePicksTheVoice: LANGUAGE sets the default voice; TTS_VOICE still wins.
func TestLanguagePicksTheVoice(t *testing.T) {
	clearEnv(t)
	t.Setenv("LANGUAGE", "RU")
	if c := FromEnv(); c.Language != "ru" || c.TTSVoice != "ru-RU-SvetlanaNeural" || c.Lang().Name != "Russian" {
		t.Errorf("LANGUAGE=RU gave %q %q", c.Language, c.TTSVoice)
	}
	t.Setenv("TTS_VOICE", "ru-RU-DmitryNeural")
	if c := FromEnv(); c.TTSVoice != "ru-RU-DmitryNeural" {
		t.Errorf("TTS_VOICE lost to the language default: %q", c.TTSVoice)
	}
}
