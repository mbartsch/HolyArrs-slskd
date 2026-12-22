package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMusicSearchVariants(t *testing.T) {
	for _, tc := range []struct {
		album, year string
		want        []string
	}{
		{"Album", "2000", []string{"Album", "Artist Album", "Artist Album 2000"}},
		{"Album", "", []string{"Album", "Artist Album"}},
		{"Album", "invalid", []string{"Album", "Artist Album"}},
		{"Greatest Hits", "2000", []string{"Artist Greatest Hits", "Artist Greatest Hits 2000"}},
		{"Live", "", []string{"Artist Live"}},
		{"Artist", "", []string{"Artist Artist"}},
	} {
		t.Run(tc.album+tc.year, func(t *testing.T) {
			var mu sync.Mutex
			var searches []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == "POST":
					var input struct {
						SearchText string `json:"searchText"`
					}
					json.NewDecoder(r.Body).Decode(&input)
					searches = append(searches, input.SearchText)
					fmt.Fprint(w, `{}`)
				case strings.HasSuffix(r.URL.Path, "/responses"):
					json.NewEncoder(w).Encode([]searchResponse{{Username: "peer", Files: found(remoteFile{"Music/Artist/" + tc.album + "/01.flac", 100})}})
				default:
					fmt.Fprint(w, `{"endedAt":"2026-12-01T00:00:00Z"}`)
				}
			}))
			defer srv.Close()
			query := url.Values{"t": {"music"}, "artist": {"Artist"}, "album": {tc.album}, "year": {tc.year}}
			result, err := testPlugin(t, srv).release(context.Background(), request("fetch", feedCall{"GET", "/api", query.Encode()}))
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			sort.Strings(searches)
			if !reflect.DeepEqual(searches, tc.want) || strings.Count(string(result.(feedAnswer).Body), "<item>") != 1 {
				t.Fatalf("searches=%q want=%q feed=%s", searches, tc.want, result.(feedAnswer).Body)
			}
		})
	}
}

func TestSearchCleanupAfterCancellationOrFailure(t *testing.T) {
	for _, mode := range []string{"cancelled", "create-failed", "responses-failed", "cleanup-failed"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var created atomic.Value
			var deleted atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case "POST":
					var input struct {
						ID string `json:"id"`
					}
					json.NewDecoder(r.Body).Decode(&input)
					created.Store(input.ID)
					if mode == "cancelled" {
						cancel()
					}
					if mode == "create-failed" {
						w.WriteHeader(http.StatusServiceUnavailable)
					}
					fmt.Fprint(w, `{}`)
				case "DELETE":
					if r.URL.Path != "/api/v0/searches/"+created.Load().(string) {
						t.Errorf("deleted another search: %s", r.URL.Path)
					}
					deleted.Add(1)
					if mode == "cleanup-failed" {
						w.WriteHeader(http.StatusServiceUnavailable)
					} else {
						w.WriteHeader(http.StatusNoContent)
					}
				default:
					if strings.HasSuffix(r.URL.Path, "/responses") {
						if mode == "responses-failed" {
							w.WriteHeader(http.StatusServiceUnavailable)
						}
						fmt.Fprint(w, `[]`)
					} else {
						fmt.Fprint(w, `{"endedAt":"2026-12-01T00:00:00Z"}`)
					}
				}
			}))
			defer srv.Close()
			_, err := testPlugin(t, srv).search(ctx, "Artist Album")
			if deleted.Load() != 1 {
				t.Fatalf("cleanup requests: %d", deleted.Load())
			}
			if mode == "cancelled" && !errors.Is(err, context.Canceled) {
				t.Fatalf("lost cancellation: %v", err)
			}
			if mode == "cleanup-failed" && err != nil {
				t.Fatalf("cleanup lost valid results: %v", err)
			}
			if mode != "cleanup-failed" && err == nil {
				t.Fatal("search failure lost")
			}
		})
	}
}

func TestCommonAlbumTitles(t *testing.T) {
	for _, title := range []string{"Greatest Hits", "Gratest Hits", "The Best Of", "Best-of 1990-2000", "The Essential Artist", "The Ultimate Collection", "Anthology", "Live", "Unplugged", "Untitled"} {
		if !commonAlbumTitle(title) {
			t.Errorf("common title allowed: %q", title)
		}
	}
	for _, title := range []string{"Black Celebration", "Speak And Spell", "Some Cool Album", "Alive"} {
		if commonAlbumTitle(title) {
			t.Errorf("specific title blocked: %q", title)
		}
	}
}

func TestAudioFormat(t *testing.T) {
	for name, want := range map[string]string{
		`Music\Album\01.FLAC`: "FLAC", "01.mp3": "MP3", "01.m4a": "M4A", "01.ogg": "OGG", "01.oga": "OGG",
		"01.opus": "OPUS", "01.wav": "WAV", "01.aiff": "AIFF", "01.aif": "AIFF",
		"cover.jpg": "", "01.flac.cue": "", "flac": "", `Music\flac.d\01`: "",
	} {
		if got := audioFormat(name); got != want {
			t.Errorf("audioFormat(%q) = %q, want %q", name, got, want)
		}
	}
}

// Most searches with results still run after 15 seconds. slskd saves their responses only once they are stopped.
func TestSearchIsStoppedAndItsResponsesRead(t *testing.T) {
	defer func(d time.Duration) { searchStop = d }(searchStop)
	searchStop = 0
	var stopped atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PUT":
			stopped.Add(1)
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/responses"):
			if stopped.Load() == 0 {
				fmt.Fprint(w, `[]`)
				return
			}
			fmt.Fprint(w, `[{"username":"peer","files":[{"filename":"Artist\\Album\\01.flac","size":100}]}]`)
		case r.Method == "GET" && stopped.Load() > 0:
			fmt.Fprint(w, `{"endedAt":"2026-11-30T14:00:00Z"}`)
		default:
			fmt.Fprint(w, `{"endedAt":null}`)
		}
	}))
	defer srv.Close()
	r, err := testPlugin(t, srv).search(context.Background(), "Artist Album")
	if err != nil || len(r) != 1 || stopped.Load() != 1 {
		t.Fatalf("responses %v, stops %d, err %v", r, stopped.Load(), err)
	}
}

func TestReleaseLimitKeepsTheBestResults(t *testing.T) {
	var peers []map[string]any
	add := func(name, ext string, free bool, queue int) {
		peers = append(peers, map[string]any{"username": name, "hasFreeUploadSlot": free, "queueLength": queue,
			"files": []map[string]any{{"filename": `Artist\Album\01.` + ext, "size": 100}}})
	}
	for i := range 30 {
		add(fmt.Sprint("mp3-", i), "mp3", true, 0)
	}
	add("flac-long-queue", "flac", false, 900)
	add("flac-short-queue", "flac", false, 3)
	add("flac-free", "flac", true, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/responses") {
			json.NewEncoder(w).Encode(peers)
			return
		}
		fmt.Fprint(w, `{"endedAt":"2026-11-30T14:00:00Z"}`)
	}))
	defer srv.Close()
	p := testPlugin(t, srv)
	p.maxReleases = 4
	offers, err := p.searchRetries(context.Background(), "", []retry{{"Artist Album", "Artist", "Artist Album"}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range offers {
		got = append(got, o.Username)
	}
	if len(got) != 4 || !reflect.DeepEqual(got[:3], []string{"flac-free", "flac-short-queue", "flac-long-queue"}) {
		t.Fatalf("kept %v", got)
	}
}
