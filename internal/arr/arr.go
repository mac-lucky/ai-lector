// Package arr asks Radarr and Sonarr which titles were made in the language voiced.
//
// A Polish film's audio track is often tagged "und", or not at all, so the
// file alone cannot tell it from a foreign one, and a lektor read over Polish
// dialogue is absurd. Radarr and Sonarr know every title's original language.
package arr

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/mac-lucky/ai-lektor/internal/config"
)

// App is one Radarr or Sonarr instance and the API list of its titles.
type App struct {
	Name, URL, Key, List string
}

// Apps returns the instances cfg configures; none when neither is set.
func Apps(cfg config.Config) []App {
	var apps []App
	if cfg.RadarrURL != "" {
		apps = append(apps, App{"radarr", cfg.RadarrURL, cfg.RadarrKey, "/api/v3/movie"})
	}
	if cfg.SonarrURL != "" {
		apps = append(apps, App{"sonarr", cfg.SonarrURL, cfg.SonarrKey, "/api/v3/series"})
	}
	return apps
}

// client follows no redirect: one would carry X-Api-Key to wherever it
// points, and a login page answered instead of the list is an error anyway.
var client = &http.Client{
	Timeout:       time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Folders returns the folder name of every title, in any of apps, whose
// original language is name (in English, as the apps report it: "Polish").
// The folder is the last element of the title's path in the app: a film's or
// a series' own directory, the same name under the library root whatever
// each container mounts it as.
func Folders(ctx context.Context, apps []App, name string) (map[string]bool, error) {
	folders := map[string]bool{}
	for _, a := range apps {
		titles, err := list(ctx, a)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", a.Name, err)
		}
		for _, t := range titles {
			if t.OriginalLanguage != nil && t.OriginalLanguage.Name == name {
				if f := path.Base(strings.TrimRight(t.Path, "/")); f != "." && f != "/" {
					folders[f] = true
				}
			}
		}
	}
	return folders, nil
}

type title struct {
	Path             string `json:"path"`
	OriginalLanguage *struct {
		Name string `json:"name"`
	} `json:"originalLanguage"`
}

func list(ctx context.Context, a App) ([]title, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL+a.List, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Api-Key", a.Key)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return nil, fmt.Errorf("GET %s: HTTP %d", a.List, resp.StatusCode)
	}
	var titles []title
	if err := json.NewDecoder(resp.Body).Decode(&titles); err != nil {
		return nil, fmt.Errorf("GET %s: %w", a.List, err)
	}
	// A fresh database or the wrong instance would pass for "nothing is Polish".
	if len(titles) == 0 {
		return nil, fmt.Errorf("GET %s lists no titles; leave %s_URL unset if it really has none", a.List, strings.ToUpper(a.Name))
	}
	return titles, nil
}

// TitleFolder returns the first directory below whichever of roots holds
// video: the film's or the series' folder. "" when the video sits directly in
// a root or in none of them.
func TitleFolder(video string, roots []string) string {
	for _, root := range roots {
		rel, err := filepath.Rel(root, video)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if first, _, nested := strings.Cut(rel, string(filepath.Separator)); nested {
			return first
		}
	}
	return ""
}
