package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
)

const pluginID = "slskd"

type plugin struct {
	slskd        api
	holy         api
	store        *store
	downloadDir  string
	aliases      map[string][]string // lowercased artist -> other names peers use
	keepSearches bool                // leave plugin searches in slskd for investigation
	audioFormat  string
	minBitrate   int
	maxReleases  int
	// creating is held while slskd creates a search: it answers 429 to a search
	// created while another is being created, so retries in parallel lost all but one.
	creating sync.Mutex
	adding   sync.Mutex // one add at a time, so a repeated one finds the first one's album
	jobLocks sync.Map   // download ID -> *sync.Mutex
}

func main() {
	defer logCriticalPanic("main")
	log.Printf("INFO %s plugin starting", pluginID)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p, err := configured()
	if err != nil {
		log.Fatalf("CRITICAL %s plugin startup failed: %v", pluginID, err)
	}
	var wg sync.WaitGroup
	for _, hook := range []string{"releases", "downloader"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer logCriticalPanic(hook + " poll")
			p.poll(ctx, hook)
		}()
	}
	wg.Wait()
}

// Keep Go's crash report and exit behavior after logging the failing component.
func logCriticalPanic(component string) {
	if cause := recover(); cause != nil {
		log.Printf("CRITICAL %s plugin panic in %s", pluginID, component)
		panic(cause)
	}
}

func configured() (*plugin, error) {
	setting := func(k string) string { return strings.TrimSpace(os.Getenv("HOLYARRS_PLUGIN_SETTING_" + k)) }
	slskdURL, err := serverURL(setting("URL"))
	if err != nil {
		return nil, errors.New("set the slskd server URL to an http(s) address without credentials or a query")
	}
	holyURL, err := serverURL(os.Getenv("HOLYARRS_PLUGIN_TARGET"))
	if err != nil {
		return nil, errors.New("HolyArrs did not provide a valid plugin target")
	}
	key, token := setting("API_KEY"), os.Getenv("HOLYARRS_PLUGIN_TOKEN")
	if key == "" || token == "" {
		return nil, errors.New("slskd API key and HolyArrs plugin token are required")
	}
	dir := setting("DOWNLOAD_DIR")
	if !strings.HasPrefix(dir, "/") || strings.Contains(dir, "\\") || strings.IndexFunc(dir, unicode.IsControl) >= 0 {
		return nil, errors.New("set Download directory to slskd's absolute Linux completed-download directory")
	}
	s, err := openStore(os.Getenv("HOLYARRS_PLUGIN_DATA"))
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return nil, errors.New("cannot access plugin state directory or state.json; check permissions and storage")
		}
		return nil, err
	}
	client := &http.Client{Timeout: 40 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	format := strings.ToUpper(setting("AUDIO_FORMAT"))
	if format != "FLAC" && format != "MP3" {
		format = ""
	}
	return &plugin{slskd: api{slskdURL, "X-API-Key", key, client, new(atomic.Int64)}, holy: api{holyURL, "Authorization", "Bearer " + token, client, new(atomic.Int64)}, store: s, downloadDir: path.Clean(dir), aliases: parseAliases(setting("ARTIST_ALIASES")), keepSearches: setting("KEEP_SEARCHES") == "true", audioFormat: format, minBitrate: min(settingInt(setting("MIN_BITRATE"), 0), 1000), maxReleases: min(settingInt(setting("MAX_RELEASES"), 100), 100)}, nil
}

func settingInt(s string, fallback int) int {
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return fallback
}

// parseAliases reads "Artist = Alias, Alias; Artist = Alias".
// shortcut: names containing , ; or = cannot be written, use a richer setting if that ever matters.
func parseAliases(s string) map[string][]string {
	out := map[string][]string{}
	for _, entry := range strings.Split(s, ";") {
		name, rest, ok := strings.Cut(entry, "=")
		name = strings.ToLower(strings.TrimSpace(name))
		if !ok || name == "" {
			continue
		}
		for _, a := range strings.Split(rest, ",") {
			if a = strings.TrimSpace(a); a != "" {
				out[name] = append(out[name], a)
			}
		}
	}
	return out
}

func serverURL(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid server URL")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

type hookJob struct {
	ID      string          `json:"id"`
	Op      string          `json:"op"`
	Payload json.RawMessage `json:"payload"`
}

func (p *plugin) poll(ctx context.Context, hook string) {
	endpoint := "/api/v1/plugin-hooks/" + hook
	slots := make(chan struct{}, 2)
	var wg sync.WaitGroup
	defer wg.Wait()
	backoff := time.Second
	for ctx.Err() == nil {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		var j hookJob
		status, err := p.holy.call(ctx, "GET", endpoint, nil, &j)
		if err != nil {
			<-slots
			log.Printf("%s poll failed: %v", hook, err)
			if !sleep(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		if status == http.StatusNoContent {
			<-slots
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			defer logCriticalPanic(hook + " job")
			started := time.Now()
			limit := 24 * time.Second
			if hook == "releases" {
				limit = 45 * time.Second
			}
			work, cancel := context.WithTimeout(ctx, limit)
			defer cancel()
			var data any
			var err error
			if hook == "releases" {
				data, err = p.release(work, j)
			} else {
				data, err = p.downloader(work, j)
			}
			answer := map[string]any{"job": j.ID, "data": data}
			if err != nil {
				log.Printf("%s job failed: job=%q op=%q elapsed=%s error=%v", hook, j.ID, j.Op, time.Since(started).Round(time.Millisecond), err)
				answer = map[string]any{"job": j.ID, "error": err.Error()}
			}
			reply, done := context.WithTimeout(ctx, 5*time.Second)
			defer done()
			if _, err := p.holy.call(reply, "POST", endpoint, answer, nil); err != nil {
				log.Printf("%s answer failed: job=%q op=%q elapsed=%s work_error=%v reply_error=%v (job may have expired or been cancelled)", hook, j.ID, j.Op, time.Since(started).Round(time.Millisecond), answer["error"], err)
			}
		}()
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
