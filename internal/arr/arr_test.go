package arr

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/mac-lucky/ai-lector/internal/config"
)

func TestFolders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "k" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v3/movie":
			_, _ = w.Write([]byte(`[
				{"path": "/movies/Polski Film (2022)", "originalLanguage": {"id": 12, "name": "Polish"}},
				{"path": "/movies/English Film (2013)", "originalLanguage": {"id": 1, "name": "English"}},
				{"path": "/kids/Bajka (2026)/", "originalLanguage": {"name": "Polish"}},
				{"path": "/movies/Unknown (2020)"}]`))
		case "/api/v3/series":
			_, _ = w.Write([]byte(`[{"path": "/tv/Serial", "originalLanguage": {"name": "Polish"}}]`))
		case "/empty":
			_, _ = w.Write([]byte(`[]`))
		case "/null":
			_, _ = w.Write([]byte(`null`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	apps := []App{{"radarr", srv.URL, "k", "/api/v3/movie"}, {"sonarr", srv.URL, "k", "/api/v3/series"}}
	got, err := Folders(context.Background(), apps, "Polish")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"Polski Film (2022)": true, "Bajka (2026)": true, "Serial": true}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for f := range want {
		if !got[f] {
			t.Errorf("%q missing from %v", f, got)
		}
	}
	// Voicing another language asks for that one's productions instead.
	if en, err := Folders(context.Background(), apps, "English"); err != nil || len(en) != 1 || !en["English Film (2013)"] {
		t.Errorf("English productions %v, %v", en, err)
	}

	// A refusal fails the lookup instead of passing for "nothing is Polish".
	if _, err := Folders(context.Background(), []App{{"radarr", srv.URL, "wrong", "/api/v3/movie"}}, "Polish"); err == nil {
		t.Error("a 401 passed as an empty list")
	}
	// So does a list with no titles at all: the wrong instance, or a fresh database.
	for _, list := range []string{"/empty", "/null"} {
		if _, err := Folders(context.Background(), []App{{"sonarr", srv.URL, "k", list}}, "Polish"); err == nil || !strings.Contains(err.Error(), "SONARR_URL") {
			t.Errorf("%s: %v, want an error naming SONARR_URL", list, err)
		}
	}
	if got, err := Folders(context.Background(), nil, "Polish"); err != nil || len(got) != 0 {
		t.Errorf("no apps: %v, %v", got, err)
	}
}

func TestTitleFolder(t *testing.T) {
	roots := []string{"/library/movies", "/library/tv"}
	for video, want := range map[string]string{
		"/library/movies/Polski Film (2022)/Polski Film (2022) WEBRip-1080p.mp4": "Polski Film (2022)",
		"/library/tv/Serial/Season 3/Serial - S03E03.mkv":                        "Serial",
		"/library/movies/loose.mp4":                                              "",
		"/elsewhere/Polski Film (2022)/x.mp4":                                    "",
		"/library/movies-old/Polski Film (2022)/x.mp4":                           "",
	} {
		if got := TitleFolder(video, roots); got != want {
			t.Errorf("TitleFolder(%q) = %q, want %q", video, got, want)
		}
	}
}

// TestLive asks the real Radarr and Sonarr (RADARR_URL, RADARR_API_KEY,
// SONARR_URL, SONARR_API_KEY) and checks LIVE_POLISH, a "|"-separated list
// of folders that must come back as Polish.
func TestLive(t *testing.T) {
	if os.Getenv("AI_LECTOR_ARR_LIVE") == "" {
		t.Skip("set AI_LECTOR_ARR_LIVE=1 and the RADARR_/SONARR_ variables")
	}
	apps := Apps(config.FromEnv())
	if len(apps) == 0 {
		t.Fatal("neither RADARR_URL nor SONARR_URL is set")
	}
	got, err := Folders(context.Background(), apps, "Polish")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d Polish titles", len(got))
	for _, f := range strings.Split(os.Getenv("LIVE_POLISH"), "|") {
		if f != "" && !got[f] {
			t.Errorf("%q is not listed as Polish", f)
		}
	}
}
