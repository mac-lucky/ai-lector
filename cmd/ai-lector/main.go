// Command ai-lector adds a lektor track (Polish by default, see LANGUAGE) to
// every video in a library that has subtitles but no audio in that language.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	_ "time/tzdata" // TZ works in an image without zoneinfo, so CRON_SCHEDULE is local time

	"github.com/mac-lucky/ai-lector/internal/arr"
	"github.com/mac-lucky/ai-lector/internal/config"
	"github.com/mac-lucky/ai-lector/internal/media"
	"github.com/mac-lucky/ai-lector/internal/normalize"
	"github.com/mac-lucky/ai-lector/internal/pipeline"
	"github.com/mac-lucky/ai-lector/internal/runner"
	"github.com/mac-lucky/ai-lector/internal/tts"
)

// Build metadata, injected via -ldflags at build time (see Dockerfile).
var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: config.LogLevel()})))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	cmd := "run"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "run":
		return cmdRun(ctx)
	case "file":
		return cmdFile(ctx, args)
	case "scan":
		return cmdScan(ctx, args)
	case "version", "--version":
		fmt.Printf("ai-lector %s (commit %s, built %s)\n", version, commit, buildDate)
		return 0
	case "help", "-h", "-help", "--help":
		usage(os.Stdout)
		return 0
	}
	usage(os.Stderr)
	return 2
}

func usage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Usage: ai-lector [command]

Commands:
  run      process the library on CRON_SCHEDULE, or once with RUN_NOW (default)
  file     voice one video: ai-lector file VIDEO [--start S --length L] [--out PATH]
           [--backend http|edge|azure] [--voice NAME] [--preview-video OUT.mp4]
  scan     count what a run would do, without speech: ai-lector scan [-v]
  version  print the version

Settings come from the environment; see the README.
`)
}

func cmdRun(ctx context.Context) int {
	cfg := config.FromEnv()
	slog.Info("ai-lector starting", "version", version, "commit", commit, "libraries", strings.Join(cfg.LibraryDirs, ","),
		"backend", cfg.TTSBackend, "schedule", cfg.CronSchedule, "run_now", cfg.RunNow, "output", cfg.OutputMode)
	if err := runner.Daemon(ctx, cfg, backendFor(cfg), llmFor(cfg)); err != nil {
		slog.Error("stopped", "err", err)
		return 1
	}
	return 0
}

func cmdFile(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("file", flag.ContinueOnError)
	start := fs.Float64("start", -1, "render only the scene starting here, in seconds")
	length := fs.Float64("length", 120, "length of that scene, in seconds")
	out := fs.String("out", "", "where to write the lektor track (default: where a run writes it, the sidecar or into the video with OUTPUT_MODE=remux; <stem>.lektor-preview.mka for a scene)")
	backendName := fs.String("backend", "", "TTS backend: http, edge or azure (default: TTS_BACKEND)")
	voice := fs.String("voice", "", "voice name (default: TTS_VOICE)")
	previewVideo := fs.String("preview-video", "", "with --start, also write a 720p mp4 of the scene with the lektor track")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		_, _ = fmt.Fprintln(os.Stderr, "usage: ai-lector file VIDEO [flags]")
		fs.PrintDefaults()
		return 2
	}
	video, err := filepath.Abs(pos[0])
	if err != nil {
		slog.Error("bad path", "video", pos[0], "err", err)
		return 2
	}

	cfg := config.FromEnv()
	if *backendName != "" {
		if !slices.Contains(config.Backends, *backendName) {
			slog.Error("unknown backend", "backend", *backendName, "choices", strings.Join(config.Backends, ", "))
			return 2
		}
		cfg.TTSBackend = *backendName
	}
	if *voice != "" {
		cfg.TTSVoice = *voice
	}
	opts := pipeline.Options{Out: *out, ByHand: true}
	if *start >= 0 {
		if *length <= 0 {
			slog.Error("--length must be above 0")
			return 2
		}
		opts.Start, opts.Length = *start, *length
	} else if *previewVideo != "" {
		slog.Error("--preview-video needs --start")
		return 2
	}
	if opts.Out != "" {
		if opts.Out, err = filepath.Abs(opts.Out); err != nil {
			slog.Error("bad path", "out", *out, "err", err)
			return 2
		}
	}

	backend, err := tts.New(ttsSettings(cfg))
	if err != nil {
		slog.Error("TTS backend cannot be set up", "backend", cfg.TTSBackend, "err", err)
		return 1
	}
	if !backend.Available(ctx) {
		slog.Error("TTS backend is not reachable", "backend", backend.Name(), "url", cfg.TTSURL)
		return 1
	}
	res, err := pipeline.Process(ctx, video, cfg, backend, llmFor(cfg), opts)
	if err != nil {
		var skip *pipeline.SkipError
		var reject *pipeline.RejectError
		switch {
		case errors.As(err, &skip):
			slog.Error("skipped", "reason", skip.Reason)
		case errors.As(err, &reject):
			slog.Error("rejected", "reason", reject.Reason)
		default:
			slog.Error("failed", "err", err)
		}
		return 1
	}
	report, _ := json.Marshal(res.Report)
	fmt.Printf("%s  %s\n", res.Output, report)

	if *previewVideo != "" {
		if err := media.PreviewVideo(ctx, video, res.Output, opts.Start, opts.Length, *previewVideo); err != nil {
			slog.Error("preview video failed", "err", err)
			return 1
		}
		fmt.Println(*previewVideo)
	}
	return 0
}

// cmdScan counts what a run would do, without speech: has audio in the language,
// subtitle found, subtitle sane.
func cmdScan(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	var verbose bool
	fs.BoolVar(&verbose, "v", false, "print why each unusable subtitle is unusable")
	fs.BoolVar(&verbose, "verbose", false, "same as -v")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg := config.FromEnv()
	l := cfg.Lang()
	native, err := arr.Folders(ctx, arr.Apps(cfg), l.Name)
	if err != nil {
		slog.Error("cannot ask which titles are "+l.Name+" productions", "err", err)
		return 1
	}
	counts := map[string]int{}
	for _, video := range runner.Videos(cfg.LibraryDirs) {
		if ctx.Err() != nil {
			return 1
		}
		if native[arr.TitleFolder(video, cfg.LibraryDirs)] {
			counts[l.Name+" production"]++
			continue
		}
		subj, err := pipeline.Check(ctx, video, "", l)
		var skip *pipeline.SkipError
		var reject *pipeline.RejectError
		switch {
		case errors.As(err, &skip):
			counts[skip.Reason]++
		case errors.As(err, &reject):
			counts["subtitle problem"]++
			if verbose {
				fmt.Printf("%s: %s\n", video, reject.Reason)
			}
		case err != nil:
			counts["unreadable"]++
		case subj.Cues == nil:
			// Extracting it reads the whole video; a run does that, a scan does not.
			counts["candidate (embedded subtitle, not checked)"]++
		default:
			counts["candidate"]++
		}
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(a, b))
	})
	for _, k := range keys {
		fmt.Printf("%6d  %s\n", counts[k], k)
	}
	return 0
}

// parseInterspersed lets flags come after positional arguments, as in
// `ai-lector file Film.mkv --start 600`.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func ttsSettings(cfg config.Config) tts.Settings {
	return tts.Settings{
		Backend:     cfg.TTSBackend,
		URL:         cfg.TTSURL,
		APIKey:      cfg.TTSAPIKey,
		Model:       cfg.TTSModel,
		Voice:       cfg.TTSVoice,
		Rate:        cfg.TTSRate,
		TimeoutSec:  cfg.TTSTimeout,
		AzureRegion: cfg.AzureRegion,
		AzureKey:    cfg.AzureKey,
	}
}

// backendFor builds the configured backend. config only lets through the
// names tts.New knows, so an error here is a bug, not a setting.
func backendFor(cfg config.Config) tts.Backend {
	b, err := tts.New(ttsSettings(cfg))
	if err != nil {
		panic(err)
	}
	return b
}

func llmFor(cfg config.Config) *normalize.LLM {
	if cfg.LLMURL == "" || cfg.LLMModel == "" {
		return nil
	}
	return &normalize.LLM{URL: cfg.LLMURL, Model: cfg.LLMModel, Key: cfg.LLMKey, Code: cfg.Language}
}
