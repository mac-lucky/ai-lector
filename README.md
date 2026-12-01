<img src="icon.svg" width="96" align="right" alt="">

# ai-lektor

[![GitHub Release](https://img.shields.io/github/v/release/mac-lucky/ai-lektor)](https://github.com/mac-lucky/ai-lektor/releases)
[![CI/CD](https://github.com/mac-lucky/ai-lektor/actions/workflows/ci.yml/badge.svg)](https://github.com/mac-lucky/ai-lektor/actions/workflows/ci.yml)
[![Platform](https://img.shields.io/badge/platform-amd64%20%7C%20arm64-blue)](https://github.com/mac-lucky/ai-lektor/pkgs/container/ai-lektor)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

ai-lektor gives a video library a Polish "lektor" track: one flat voice reading
the Polish subtitles over the original audio, which is turned down under each
line and back up between them, the way Polish TV has voiced foreign films for
decades. It runs as a container next to the library, wakes up on a cron
schedule, and voices every video that has Polish subtitles but no Polish audio.
The speech itself comes from a text-to-speech engine: a local model on a GPU
box behind an OpenAI-style HTTP endpoint, or Microsoft's Polish neural voices.
Other countries voice films the same way, so `LANGUAGE` switches it to
Russian, Ukrainian, Bulgarian, Lithuanian or Latvian (see
[Other languages](#other-languages)).

The track goes into a sidecar file next to the video, so the video itself is
never touched. Jellyfin, for one, offers it as an extra audio track.

## Quick start

You need Docker, a library with Polish subtitles next to the videos or inside
them (Bazarr is a good source), and one of the TTS backends below. The free
`edge` backend needs nothing else:

```yaml
services:
  ai-lektor:
    image: ghcr.io/mac-lucky/ai-lektor:latest
    container_name: ai-lektor
    restart: unless-stopped
    user: "99:100"
    environment:
      TZ: "Europe/Warsaw"
      LIBRARY_DIRS: "/library/movies,/library/tv"
      CRON_SCHEDULE: "0 1 * * *"
      TTS_BACKEND: "edge"
      TTS_VOICE: "pl-PL-MarekNeural"
      TTS_RATE: "1.2"
    volumes:
      - /mnt/user/media/movies:/library/movies
      - /mnt/user/media/tv:/library/tv
      - /mnt/user/appdata/ai-lektor/state:/state
      - /mnt/user/appdata/ai-lektor/work:/tmp/ai-lektor
```

Try it on one scene before letting it loose on the library (see
[Trying one file](#trying-one-file)), and set `RADARR_URL` / `SONARR_URL` if
your library holds Polish films: their audio is often not tagged as Polish.

## How it decides what to voice

Polish below stands for whatever `LANGUAGE` is set to.

Each run walks `LIBRARY_DIRS` (`.mkv`, `.mp4`, `.m4v`, `.avi`; hidden and `@`
directories are left out) and, for every video not modified in the last hour
(an import may still be copying it in):

1. Skips it when it already has Polish audio: a track tagged Polish, or one
   whose title says lektor, polski or dubbing. Skips it when it has no audio
   track at all. With `RADARR_URL` / `SONARR_URL` set, also skips every title
   Radarr or Sonarr list with Polish as its original language, since a Polish
   film's audio is often tagged `und` or not at all; a lektor sidecar such a
   title got earlier is deleted (in `remux` mode the track stays in the video). The lookup runs once per run; when it fails,
   or an instance answers with no titles at all (the wrong instance, or a fresh database), the run voices nothing.
2. Picks the Polish subtitle: a sidecar `<video>.pl.srt` (also `.pol.srt`,
   and so on; forced files are ignored, a hearing-impaired one is used only
   when there is nothing else), else a Polish text subtitle inside the video.
   No Polish subtitle means a skip.
3. Rejects subtitle files whose timing cannot be right: too few lines, lines
   running well past the end of the video or stopping before half of it, or
   nearly every line lasting exactly as long as the others. Lines that start
   after the video ends are left out of these checks when they are at most a
   third of the file (a making-of segment or a song the release cut); the sync
   below then drops whatever still lands outside the audio. With `SYNC=false`
   nothing checks the timing, so those lines are simply dropped.
4. Detects speech in the original audio and lines the subtitles up with it,
   fixing a constant offset, a frame-rate mismatch or a cut that shifts part
   of the file. A subtitle that still does not match the speech is rejected
   (`MIN_SYNC_SCORE`), since a lektor reading the wrong scene is worse than
   none.
5. Cleans the text for reading aloud (drops subtitle-site ads, markup,
   sound descriptions and lyrics, joins sentences split across lines, expands
   symbols and abbreviations), optionally asks an LLM to put numbers in the
   right grammatical case and shorten lines too long for their slot,
   synthesizes every line, and places each one just after its subtitle
   appears, speeding a line up (up to `MAX_TEMPO`) rather than letting it run
   into the next.
6. Mixes the voice over the ducked original and writes the track.

What happened to each video is kept in `STATE_DIR/state.json`. A voiced or
skipped video is not looked at again until the video file or its sidecar
subtitle changes (size or modification time), so a Sonarr/Radarr upgrade or a
new subtitle from Bazarr makes it due again; if the new release cannot be
voiced, the old release's track is deleted rather than left playing out of
sync. A voiced video whose track has gone missing is voiced again. A rejected
or failed video is retried after 1, 3, 7 and then every 30 days. A
`state.json` that does not parse is kept as `state.json.broken`, and until a
run has gone through the whole library (every directory read, every
`LIBRARY_DIRS` root holding something, no deadline reached, not stopped, the
state saved) a video with no entry whose lektor track is newer than the video
and its subtitle is recorded as voiced rather than voiced again (sidecar mode
only). Deleting `state.json`
(with no `.broken` next to it) still voices everything again. At the end of a
run, the entries of videos gone from a directory that still lists anything
(an upgrade's old file name, say) are dropped; an empty or unreadable
directory keeps its entries, as a share not mounted yet looks the same.

A run does nothing when the TTS backend does not answer (the GPU box is off,
say), and stops early when it goes away mid-run or fails three videos with
none voiced in between (skips and rejects never ask it, so they do not count).
Those failures are not held against the videos, except that a video whose
synthesis failed three times, over any number of runs, then backs off like a
failed one: a line the engine always refuses would otherwise hold the run up
at that video forever. `RUN_DEADLINE` ends a run after a set time; the rest of
the library waits for the next one.

## What it writes

By default a sidecar next to the video, `<video stem>.pl.lektor.mka`: one AAC
track tagged `language=pol`, title "Lektor AI" (`.ru.lektor.mka` and `rus` with
`LANGUAGE=ru`, and so on). Jellyfin lists it as an extra
audio track of the video. The video file is never touched. When the video is
deleted or renamed, the next run deletes its orphaned sidecar. A sidecar that
`ai-lektor file` wrote next to a container a run does not voice (`.ts`,
`.m2ts`, `.mts`, `.webm`, `.mov`, `.mpg`, `.mpeg`, `.wmv`, `.vob`, `.flv`,
`.ogv`, `.3gp`) stays while that video is there.

With `OUTPUT_MODE=remux` the track goes into the video instead, as an extra
non-default audio track (ffmpeg stream copy, written to a temporary file and
renamed over the original only if the video did not change while it was being
voiced), for players that do not read external audio files. This rewrites every video it voices, so try the sidecar first.

## Running it

The image runs as `99:100` (Unraid's `nobody:users`) so the tracks it writes
get the same owner as the rest of the share; set `user:` to whatever owns your
library. `RUN_NOW=true` makes one pass and exits, which is handy the first time:

```sh
docker run --rm -e RUN_NOW=true -e TTS_BACKEND=edge \
  -v /mnt/user/media/movies:/library/movies -v /mnt/user/appdata/ai-lektor/state:/state \
  ghcr.io/mac-lucky/ai-lektor:latest
```

The container handles `SIGTERM`: the videos being voiced are dropped and wait
for the next run, while every track already written stays recorded as done.

## Settings

Every setting is an environment variable. A value that does not parse is
logged by name and replaced with its default, so a typo never stops the
container.

| Variable | Default | Meaning |
|---|---|---|
| `LANGUAGE` | `pl` | Language to voice: `pl`, `ru`, `uk`, `bg`, `lt` or `lv` (see [Other languages](#other-languages)) |
| `LIBRARY_DIRS` | `/library/movies,/library/tv` | Comma-separated directories to voice |
| `STATE_DIR` | `/state` | Where `state.json` lives |
| `WORK_DIR` | `/tmp/ai-lektor` | Scratch space and the clip cache (`clips/`). A video's clips are deleted once its track is written (kept with `KEEP_WORK`); clips of a video that failed stay for the rerun, and any unused for 7 days are deleted at the start of a run. While a video is voiced, its directory here also holds its original track decoded once for the mix (raw float, about 1.4 GB per hour of video), so leave room for `VIDEO_CONCURRENCY` of them. Mount it on a disk rather than leaving it inside the container |
| `CRON_SCHEDULE` | `0 1 * * *` | When a run starts (5-field cron, container local time; set `TZ`) |
| `RUN_NOW` | `false` | Make one run now and exit |
| `RUN_DEADLINE` | `25200` | Seconds after which a run stops starting new videos; `0` for no limit |
| `VIDEO_CONCURRENCY` | `2` | Videos voiced at once, so one's synthesis overlaps another's sync and mix |
| `TTS_BACKEND` | `http` | `http`, `azure` or `edge` (see below) |
| `TTS_URL` | | `http` backend base URL, serving `/health` and `/v1/audio/speech` |
| `TTS_API_KEY` | | Bearer token sent to `TTS_URL`, for a server that wants one (`tts-server/` with `TTS_SERVER_TOKEN`); `TTS_API_KEY_FILE` reads it from a file. Not part of the clip cache key |
| `TTS_MODEL` | | Sent as `model` to the `http` backend |
| `TTS_VOICE` | the language's voice | Voice name, `pl-PL-MarekNeural` for Polish (see [Other languages](#other-languages)); for `http`, whatever the server accepts |
| `TTS_RATE` | `1.0` | Speaking rate, 0.5 to 2.0; a lektor reads a little faster than a TTS default |
| `TTS_CONCURRENCY` | `4` | Requests in flight across all videos: lines, or with `edge` batches of up to 40 lines |
| `TTS_TIMEOUT` | `120` | Seconds per synthesis request |
| `AZURE_SPEECH_REGION` | | Azure Speech region, e.g. `westeurope` |
| `AZURE_SPEECH_KEY` | | Azure Speech key; `AZURE_SPEECH_KEY_FILE` reads it from a file |
| `LLM_URL` | | Optional OpenAI-compatible chat endpoint (base URL, e.g. `http://llm:8080/v1`) that rewrites lines for reading aloud and shortens the ones that do not fit |
| `LLM_MODEL` | | Model name for `LLM_URL`; both must be set to use it |
| `LLM_API_KEY` | | Bearer token for `LLM_URL`; `LLM_API_KEY_FILE` reads it from a file |
| `RADARR_URL` | | Radarr base URL (e.g. `http://radarr:7878`), asked for the films whose original language is the one voiced |
| `RADARR_API_KEY` | | Radarr API key; `RADARR_API_KEY_FILE` reads it from a file |
| `SONARR_URL` | | Sonarr base URL (e.g. `http://sonarr:8989`), asked the same for series |
| `SONARR_API_KEY` | | Sonarr API key; `SONARR_API_KEY_FILE` reads it from a file |
| `DUCK_GAIN` | `0.3` | Level of the original audio under a line, 0 to 1 |
| `DUCK_RAMP` | `0.15` | Seconds to fade the original down and back up |
| `VOICE_LAG` | `0.35` | Seconds after a subtitle appears that its line starts |
| `MAX_LAG` | `1.5` | A line starting later than this behind its subtitle counts as late in the report |
| `MAX_TEMPO` | `1.15` | Fastest a line may be sped up to fit before the next one, 1 to 2 |
| `VOICE_LEVEL` | `0.12` | Voice RMS when the original has no detectable speech; otherwise the voice is matched to the speech it covers |
| `SYNC` | `true` | Line the subtitles up with the speech and reject those that do not match; `false` voices the subtitle timing as it is |
| `MIN_SYNC_SCORE` | `1.5` | Lowest alignment score a subtitle may have and still be voiced; the default comes from calibration on real episodes (another video's subtitle scores 0 to 0.1, the right one 2.5 to 12) |
| `OUTPUT_MODE` | `sidecar` | `sidecar` or `remux` (see above) |
| `KEEP_WORK` | `false` | Keep each video's scratch directory, for debugging |
| `LOG_LEVEL` | `INFO` | `DEBUG`, `INFO`, `WARNING` or `ERROR` |

Use the `_FILE` forms for keys in a compose file: the value then stays out of
the container's environment, `docker inspect` and a printed compose config.

## Other languages

`LANGUAGE` picks the language a container voices. It decides which subtitle
files and tracks count (`Film.ru.srt`, a track tagged `rus`), which audio means
the video needs nothing, which titles Radarr and Sonarr report as made in that
language, the code page of old subtitles that are not UTF-8, the default voice,
and the name and tag of the track written.

| `LANGUAGE` | Language | Track tag | Default voice | Old subtitles |
|---|---|---|---|---|
| `pl` | Polish | `pol` | `pl-PL-MarekNeural` | Windows-1250 |
| `ru` | Russian | `rus` | `ru-RU-SvetlanaNeural` | Windows-1251 |
| `uk` | Ukrainian | `ukr` | `uk-UA-OstapNeural` | Windows-1251 |
| `bg` | Bulgarian | `bul` | `bg-BG-BorislavNeural` | Windows-1251 |
| `lt` | Lithuanian | `lit` | `lt-LT-LeonasNeural` | Windows-1257 |
| `lv` | Latvian | `lav` | `lv-LV-NilsNeural` | Windows-1257 |

Every default voice is male except the Russian one: the free `edge` service
refuses `ru-RU-DmitryNeural`. `TTS_VOICE` picks any other voice.

Polish gets the most care: its symbols and abbreviations (`5 %`, `dr`, `np.`)
are spelled out before synthesis and its subtitle-site ads are recognised.
The other languages leave symbols to the voice, which reads most of them
right, and an `LLM_URL` rewrite works in all of them.

To voice two languages, run two containers with their own `LANGUAGE` and
`STATE_DIR`; their tracks have different names, so they do not collide. Keep
one `STATE_DIR` per language: after `LANGUAGE` changes on an existing one, the
old language's tracks are no longer cleaned up when their video goes. With the
`http` backend and `tts-server/`, set its `TTS_LANGUAGE` to the same code.

## TTS backends

**`http`** is a TTS model on your own GPU, behind an OpenAI-style speech
endpoint. ai-lektor needs two routes:

- `GET {TTS_URL}/health` answers 2xx when the server is up. A run starts only
  when it does.
- `POST {TTS_URL}/v1/audio/speech` with a JSON body
  `{"model": TTS_MODEL, "voice": TTS_VOICE, "input": "<one line>", "response_format": "wav"}`
  returns the audio of that line with an `audio/*` or
  `application/octet-stream` content type, in any format ffmpeg reads. A
  4xx/5xx status, or any other content type, is a failure; failed lines are
  retried with back-off.

With `TTS_API_KEY` set, both requests carry `Authorization: Bearer <key>`.

ai-lektor applies `TTS_RATE` itself afterwards (ffmpeg `atempo`, pitch kept),
so the server is never asked for a speed and changing `TTS_RATE` reuses the
cached clips. Servers that already speak this protocol, such
as vLLM-Omni serving a TTS model, work as they are. For a model that is only a
Python package, `tts-server/` in this repository wraps it in that protocol;
see the docstring at the top of `tts-server/server.py`.

**`azure`** is Azure AI Speech, the official route to the Polish neural
voices (`pl-PL-MarekNeural`, `pl-PL-ZofiaNeural`). It needs
`AZURE_SPEECH_REGION` and `AZURE_SPEECH_KEY`, and a library costs real money
at the per-character price.

**`edge`** uses the read-aloud voices of the Edge browser: the same Marek as
Azure, free and unofficial, so Microsoft can change or close it without
notice. The service refuses an address that opens many connections in a short
time, so ai-lektor sends a video's lines in batches of up to 40 per request,
one line each, and cuts the reply into a clip per line halfway through the
pauses, by the sentence and word timestamps the service sends with the audio.
A line it cannot place that way (the service split or read it differently)
is read alone. A request reads for about 40 s, so `TTS_CONCURRENCY` 4 opens
only about six connections a minute, well below the bursts the service refuses.

Synthesized lines are cached in `WORK_DIR/clips` by text and voice, so a rerun
after a failure does not synthesize them again. With a sidecar subtitle, a
video's lines go to the engine while its audio is still being read and lined
up (reading the audio out of a 4K remux takes minutes); the sync changes few
of them, and those are synthesized after it. An embedded subtitle comes out of
that same read of the file, so its lines wait for it (a scene with `file
--start` extracts it first instead). Synthesis waits for the sync with `LLM_URL`, since the
rewrite fits each line to its synced slot, and when a video is retried after
it was rejected or failed with the same video and subtitle.

## Trying one file

`ai-lektor file` voices a single video with the same settings, ignoring the
state. With `--start` it renders only one scene, which is the quick way to
judge a voice, a rate or the ducking before letting it loose on the library:

```sh
docker exec -e TTS_RATE=1.15 ai-lektor ai-lektor file "/library/movies/Film (2024)/Film.mkv" \
  --start 600 --length 120 --preview-video /state/preview.mp4
```

It prints where the track went and a JSON report (sync method and score, lines,
late and sped-up lines). It may run while the daemon in the same container
voices the library without breaking the daemon's work: its scratch directory
is under `WORK_DIR/file/`, and the clips it synthesizes, or finds it cannot
read, stay in the cache rather than being deleted (unused ones go after 7
days, like any clip; the daemon deletes an unreadable one it needs). The other
way round is not covered: the daemon deletes a clip once its own videos are
done with it, so a `file` run that shares a line with one may fail with "clip
... is not audio ffmpeg can read"; run it again. Flags:

| Flag | Meaning |
|---|---|
| `--start S` | Render only the scene from second `S`; the alignment score is reported, not enforced |
| `--length L` | Length of that scene in seconds (default 120) |
| `--out PATH` | Where to write the track; default where a run writes it (the sidecar, or into the video with `OUTPUT_MODE=remux`), or `<video stem>.lektor-preview.mka` for a scene |
| `--backend NAME` | Override `TTS_BACKEND` |
| `--voice NAME` | Override `TTS_VOICE` |
| `--preview-video PATH` | With `--start`, also write a 720p mp4 of the scene with the lektor track |

`ai-lektor scan [-v]` counts what a run would find (Polish audio already
there, subtitle missing, subtitle unusable, candidates) without any speech;
`-v` prints why each unusable subtitle is unusable.

## Building

```sh
go build ./... && go test ./...
docker build -t ai-lektor .
```

The image is Alpine with ffmpeg and a static Go binary (no cgo; the speech
detector runs in pure Go). CI tests every push to `master`; a `v*` tag
publishes `ghcr.io/mac-lucky/ai-lektor` for amd64 and arm64.

## License

MIT, see [LICENSE](LICENSE). The bundled Silero VAD model
(`internal/vad/silero_vad.onnx`) is MIT as well, see
[internal/vad/LICENSE.silero](internal/vad/LICENSE.silero).
