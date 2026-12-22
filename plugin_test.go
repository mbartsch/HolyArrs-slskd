package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func request(op string, payload any) hookJob {
	b, _ := json.Marshal(payload)
	return hookJob{ID: "test", Op: op, Payload: b}
}

func TestGroupingAndSafePaths(t *testing.T) {
	files := []remoteFile{
		{`Music\Artist\Album\CD1\01 First.flac`, 100},
		{`Music\Artist\Album\CD2\02 Second.flac`, 200},
		{`Music\Artist\Album\CD1\01 First.flac`, 100}, // repeated response
		{`Music\Artist\Album MP3\01 First.mp3`, 80},
		{`Music\Artist\Album\cover.jpg`, 20},
		{`Music\Artist\Album\..\unsafe.flac`, 100},
		{`Music\Artist\Other\wrong.flac`, 100},
	}
	offers := groupOffers([]searchResponse{{Username: "peer", Files: found(files...)}, {Username: "other-peer", Files: found(files[:1]...)}}, "Artist", "Artist Album")
	if len(offers) != 3 {
		t.Fatalf("offers: %+v", offers)
	}
	var flac offer
	for _, o := range offers {
		if o.Username == "peer" && strings.Contains(o.Title, "FLAC") {
			flac = o
		}
	}
	if len(flac.Files) != 2 || flac.Title != "Artist - Album [FLAC]" || !reflect.DeepEqual(flac.Paths, []string{"CD1", "CD2"}) {
		t.Fatalf("FLAC grouping: %+v", flac)
	}
	again := groupOffers([]searchResponse{{Username: "other-peer", Files: found(files[:1]...)}, {Username: "peer", Files: found(files...)}}, "Artist", "Artist Album")
	for i := range offers {
		offers[i].Created = 0
	}
	for i := range again {
		again[i].Created = 0
	}
	if !reflect.DeepEqual(offers, again) {
		t.Fatal("results depend on response order")
	}
	collision := []remoteFile{{`Music\Artist\Album\CD1\01.flac`, 100}, {`Music\Artist\Album\CD2\01.flac`, 200}}
	got := groupOffers([]searchResponse{{Username: "peer", Files: found(collision...)}}, "Artist", "Artist Album")
	if len(got) != 1 || reflect.DeepEqual(got[0].Paths[0], got[0].Paths[1]) {
		t.Fatalf("disc filename collision should be preserved in separate folders: %+v", got)
	}
	for _, good := range []string{`a\Who Are You?.flac`, `a\Part: Two.flac`, `a/"Heroes" <live> *|*.flac`} {
		if !validFile(remoteFile{good, 1}) {
			t.Errorf("name slskd can save was dropped: %q", good)
		}
	}
	for _, bad := range []remoteFile{{"a/../b.flac", 1}, {"a/track\n.flac", 1}, {"a/track.flac", 0}, {"a/track.flac", 1 << 41}} {
		if validFile(bad) {
			t.Errorf("unsafe file accepted: %+v", bad)
		}
	}
}

func TestSourceContractSearchAndDescriptor(t *testing.T) {
	var deleted atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "secret" {
			t.Error("missing slskd credential")
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v0/searches":
			var in map[string]any
			json.NewDecoder(r.Body).Decode(&in)
			if (in["searchText"] != "Artist Album" && in["searchText"] != "Album") || in["searchTimeout"] != float64(15000) {
				t.Errorf("search request: %+v", in)
			}
			fmt.Fprint(w, `{}`)
		case r.Method == "DELETE":
			deleted.Add(1)
			w.WriteHeader(204)
		case strings.HasSuffix(r.URL.Path, "/responses"):
			fmt.Fprint(w, `[{"username":"peer","files":[{"filename":"Music\\Artist\\Album\\01.flac","size":100}]}]`)
		default:
			fmt.Fprint(w, `{"state":"Completed, TimedOut","isComplete":true,"endedAt":"2026-11-30T14:00:00Z"}`)
		}
	}))
	defer srv.Close()
	p := testPlugin(t, srv)
	result, err := p.release(context.Background(), request("fetch", feedCall{"GET", "/api", "t=music&artist=Artist&album=Album"}))
	if err != nil {
		t.Fatal(err)
	}
	answer := result.(feedAnswer)
	var feed struct {
		Items []struct {
			Title string `xml:"title"`
			GUID  string `xml:"guid"`
			Link  string `xml:"link"`
			Attrs []struct {
				XMLName xml.Name
				Name    string `xml:"name,attr"`
				Value   string `xml:"value,attr"`
			} `xml:"attr"`
		} `xml:"channel>item"`
	}
	if err := xml.Unmarshal(answer.Body, &feed); err != nil {
		t.Fatalf("RSS %s: %v", answer.Body, err)
	}
	if deleted.Load() != 2 || len(feed.Items) != 1 {
		t.Fatalf("feed: %s, searches deleted: %d", answer.Body, deleted.Load())
	}
	item := feed.Items[0]
	if item.Link != "plugin://slskd/get/"+item.GUID || item.Title != "Artist - Album [FLAC]" {
		t.Fatalf("item: %+v", item)
	}
	if len(item.Attrs) != 2 || item.Attrs[0].XMLName.Space != "http://torznab.com/schemas/2015/feed" {
		t.Fatalf("Torznab attributes: %+v", item.Attrs)
	}
	result, err = p.release(context.Background(), request("fetch", feedCall{"GET", "/get/" + item.GUID, ""}))
	if err != nil {
		t.Fatal(err)
	}
	var d descriptor
	if err := json.Unmarshal(result.(feedAnswer).Body, &d); err != nil || d.OfferID != item.GUID {
		t.Fatalf("descriptor: %+v, %v", d, err)
	}
	reloaded, err := openStore(filepath.Dir(p.store.path))
	if err != nil || len(reloaded.state.Offers) != 1 {
		t.Fatalf("offers not persisted: %v", err)
	}
	result, err = p.release(context.Background(), request("fetch", feedCall{"GET", "/api", "t=music"}))
	if err != nil || strings.Contains(string(result.(feedAnswer).Body), "<item>") {
		t.Fatal("empty search must be an empty feed")
	}
}

func testPlugin(t *testing.T, srv *httptest.Server) *plugin {
	t.Helper()
	s, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &plugin{slskd: api{srv.URL, "X-API-Key", "secret", srv.Client(), new(atomic.Int64)}, store: s, downloadDir: "/downloads"}
}

type fakeSlskd struct {
	mu        sync.Mutex
	batches   map[string]batch
	posts     int
	lostReply bool
	deleted   []string
	directory map[string]string
}

func (f *fakeSlskd) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == "GET" && r.URL.Query().Get("recursive") == "true":
		if body, ok := f.directory[r.URL.EscapedPath()]; ok {
			fmt.Fprint(w, body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	case r.Method == "GET":
		id := strings.TrimPrefix(r.URL.Path, "/api/v0/transfers/downloads/batches/")
		b, ok := f.batches[id]
		if !ok {
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(b)
	case r.Method == "POST":
		var in struct {
			ID, Username string
			Files        []remoteFile
			Options      struct{ Destination string }
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			panic(err)
		}
		f.posts++
		if _, ok := f.batches[in.ID]; ok {
			w.WriteHeader(409)
			return
		}
		b := batch{ID: in.ID, Username: in.Username}
		b.Options.Destination = in.Options.Destination
		for _, file := range in.Files {
			b.Transfers = append(b.Transfers, transfer{ID: uuid(), BatchID: in.ID, Filename: file.Filename, Size: file.Size, State: "Queued, Remotely"})
		}
		f.batches[in.ID] = b
		if f.lostReply {
			f.lostReply = false
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"batch": b, "failures": []any{}})
	case r.Method == "DELETE":
		f.deleted = append(f.deleted, r.URL.RequestURI())
		w.WriteHeader(204)
	default:
		w.WriteHeader(405)
	}
}

func seedOffer(t *testing.T, p *plugin) (string, []byte) {
	t.Helper()
	o := offer{Username: "peer", Title: "Artist - Album [FLAC]", Files: []remoteFile{{`Music\Artist\Album\01.flac`, 100}, {`Music\Artist\Album\02.flac`, 200}}, Created: time.Now().Unix()}
	id := offerID(o)
	next := p.store.copy()
	next.Offers[id] = o
	if err := p.store.save(next); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(descriptor{id})
	return id, b
}

func TestListContinuesAfterJobError(t *testing.T) {
	goodID, badID := uuid(), uuid()
	o := offer{Username: "peer", Title: "Album", Files: []remoteFile{{"Album/01.flac", 100}}}
	b := batch{ID: goodID, Username: o.Username, Transfers: []transfer{{ID: uuid(), BatchID: goodID, Filename: o.Files[0].Filename, Size: 100, State: "Completed, Succeeded"}}}
	b.Options.Destination = destination(goodID)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == "/api/v0/transfers/downloads/batches/"+goodID {
			json.NewEncoder(w).Encode(b)
			return
		}
		if r.Method == "GET" && r.URL.RequestURI() == downloadDirectoryEndpoint(goodID)+"?recursive=true" {
			fmt.Fprint(w, `{"files":[{"name":"01.flac","fullName":"01.flac","length":100}]}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	p := testPlugin(t, srv)
	p.store.state.Jobs[goodID] = record{Offer: o, Category: "music", Sent: true}
	p.store.state.Jobs[badID] = record{Offer: o, Category: "music", Created: time.Now().Unix()}
	for range 2 {
		answer, err := p.downloader(context.Background(), request("list", map[string]string{"category": "music"}))
		if err != nil {
			t.Fatal(err)
		}
		jobs := map[string]downloadJob{}
		for _, j := range answer.([]downloadJob) {
			jobs[j.ID] = j
		}
		if len(jobs) != 2 || jobs[goodID].State != "finished" || jobs[goodID].Progress != 1 {
			t.Fatalf("completed job blocked: %+v", jobs)
		}
		if j := jobs[badID]; j.State != "paused" || !strings.Contains(j.Detail, "HTTP 404") || j.ContentPath != "/downloads/"+destination(badID) {
			t.Fatalf("job error hidden: %+v", j)
		}
	}
}

func TestGrabLostReplyRestartProgressAndRemoval(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}, lostReply: true}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	p := testPlugin(t, srv)
	_, payload := seedOffer(t, p)
	add := request("add", map[string]any{"file": payload, "category": "music"})
	if _, err := p.downloader(context.Background(), add); err == nil {
		t.Fatal("lost reply must fail the hook")
	}
	if len(p.store.state.Jobs) != 1 || f.posts != 1 {
		t.Fatal("no durable record before enqueue")
	}
	s, err := openStore(filepath.Dir(p.store.path))
	if err != nil {
		t.Fatal(err)
	}
	p.store = s
	answer, err := p.downloader(context.Background(), add)
	if err != nil {
		t.Fatal(err)
	}
	id := answer.(map[string]string)["id"]
	if f.posts != 1 || !p.store.state.Jobs[id].Sent {
		t.Fatal("restart enqueued a duplicate")
	}
	if _, err := p.downloader(context.Background(), add); err != nil || f.posts != 1 {
		t.Fatalf("repeat add: %v, posts %d", err, f.posts)
	}
	f.mu.Lock()
	b := f.batches[id]
	b.Transfers[0].State = "Completed, Succeeded"
	b.Transfers[1].State = "InProgress, Downloading"
	b.Transfers[1].BytesTransferred = 100
	f.batches[id] = b
	f.mu.Unlock()
	answer, err = p.downloader(context.Background(), request("get", map[string]string{"id": id}))
	if err != nil {
		t.Fatal(err)
	}
	j := answer.(downloadJob)
	if j.State != "downloading" || j.Progress != float64(200)/300 || j.Files[0].Name != "01.flac" || j.SavePath != "/downloads/holyarrs/"+id {
		t.Fatalf("progress: %+v", j)
	}
	f.mu.Lock()
	b.Transfers[1].State = "Completed, Succeeded"
	ended := time.Now()
	b.Transfers[1].EndedAt = &ended
	f.batches[id] = b
	f.directory = map[string]string{downloadDirectoryEndpoint(id): `{"files":[{"name":"01.flac","fullName":"01.flac","length":100}]}`}
	f.mu.Unlock()
	answer, err = p.downloader(context.Background(), request("get", map[string]string{"id": id}))
	if err != nil || answer.(downloadJob).State != "queued" || p.store.state.Jobs[id].Completed {
		t.Fatalf("no grace period for slskd to move files: %+v, %v", answer, err)
	}
	f.mu.Lock()
	ended = time.Now().Add(-2 * time.Minute)
	f.mu.Unlock()
	answer, err = p.downloader(context.Background(), request("get", map[string]string{"id": id}))
	if err != nil || answer.(downloadJob).State != "failed" || p.store.state.Jobs[id].Completed {
		t.Fatalf("misplaced file accepted: %+v, %v", answer, err)
	}
	f.mu.Lock()
	f.directory[downloadDirectoryEndpoint(id)] = `{"files":[{"name":"01.flac","fullName":"01.flac","length":100},{"name":"02.flac","fullName":"02.flac","length":200}]}`
	f.mu.Unlock()
	answer, err = p.downloader(context.Background(), request("get", map[string]string{"id": id}))
	if err != nil || answer.(downloadJob).State != "finished" || answer.(downloadJob).Progress != 1 {
		t.Fatalf("completion: %+v, %v", answer, err)
	}
	s, err = openStore(filepath.Dir(p.store.path))
	if err != nil {
		t.Fatal(err)
	}
	p.store = s
	// Completion survives restart; status and removal must work without slskd.
	srv.Close()
	answer, err = p.downloader(context.Background(), request("get", map[string]string{"id": id}))
	if err != nil || answer.(downloadJob).State != "finished" || answer.(downloadJob).Progress != 1 {
		t.Fatalf("cached completion: %+v, %v", answer, err)
	}
	for _, op := range []string{"pause", "resume"} {
		if _, err := p.downloader(context.Background(), request(op, map[string]string{"id": id})); err == nil {
			t.Errorf("%s falsely supported", op)
		}
	}
	if _, err := p.downloader(context.Background(), request("remove", map[string]any{"id": id, "delete_files": true})); err == nil || len(f.deleted) != 0 {
		t.Fatal("unsafe file deletion")
	}
	if _, err := p.downloader(context.Background(), request("remove", map[string]any{"id": id})); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 0 || kept(p, id) || len(f.batches[id].Transfers) != 2 {
		t.Fatalf("removal: %+v", f.deleted)
	}
	if _, err := p.downloader(context.Background(), request("get", map[string]string{"id": id})); err == nil {
		t.Fatal("removed job returned")
	}
	answer, err = p.downloader(context.Background(), request("list", map[string]string{"category": "music"}))
	if err != nil || len(answer.([]downloadJob)) != 0 {
		t.Fatalf("removed job listed: %+v %v", answer, err)
	}
}

func TestMultiDiscCreatesOwnedBatchesAndReportsRelativePaths(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	p := testPlugin(t, srv)
	o := offer{Username: "peer", Title: "Album", Files: []remoteFile{{"Music/Album/CD1/01.flac", 100}, {"Music/Album/CD2/01.flac", 200}}, Paths: []string{"CD1", "CD2"}, Created: time.Now().Unix()}
	id := offerID(o)
	p.store.state.Offers[id] = o
	payload, _ := json.Marshal(descriptor{id})
	answer, err := p.downloader(context.Background(), request("add", map[string]any{"file": payload, "category": "music"}))
	if err != nil {
		t.Fatal(err)
	}
	jobID := answer.(map[string]string)["id"]
	r := p.store.state.Jobs[jobID]
	if f.posts != 2 || len(r.Batches) != 2 {
		t.Fatalf("batches: posts=%d records=%+v", f.posts, r.Batches)
	}
	want := map[string]string{"holyarrs/" + jobID + "/CD1": "CD1/01.flac", "holyarrs/" + jobID + "/CD2": "CD2/01.flac"}
	for _, br := range r.Batches {
		if want[br.Destination] == "" || len(br.Files) != 1 {
			t.Fatalf("unexpected batch: %+v", br)
		}
		delete(want, br.Destination)
	}
	if len(want) != 0 {
		t.Fatalf("missing destinations: %v", want)
	}
	job, err := p.job(context.Background(), jobID, r)
	if err != nil || len(job.Files) != 2 || job.Files[0].Name != "CD1/01.flac" || job.Files[1].Name != "CD2/01.flac" {
		t.Fatalf("reported paths: %+v, %v", job.Files, err)
	}
	f.mu.Lock()
	for _, br := range r.Batches {
		f.batches[br.ID].Transfers[0].State = "Completed, Succeeded"
	}
	f.directory = map[string]string{downloadDirectoryEndpoint(jobID): `{"name":"album","fullName":"","files":[
		{"name":"01.flac","fullName":"CD1/01.flac","length":100},
		{"name":"01.flac","fullName":"CD2/01.flac","length":200}],
		"directories":[{"name":"CD1","fullName":"CD1"},{"name":"CD2","fullName":"CD2"}]}`}
	f.mu.Unlock()
	job, err = p.job(context.Background(), jobID, r)
	if err != nil || job.State != "finished" {
		t.Fatalf("multi-disc completion: %+v, %v", job, err)
	}
}

func TestIncompleteBatchAndScheduledRetry(t *testing.T) {
	r := record{Offer: offer{Files: []remoteFile{{"a/01.flac", 100}, {"a/02.flac", 200}}}}
	b := batch{Transfers: []transfer{{Filename: "a/01.flac", State: "Completed, Succeeded"}}}
	if j := summarize("/downloads", "id", r, b); j.State != "failed" || j.Progress == 1 {
		t.Fatalf("partial album finished: %+v", j)
	}
	next := time.Now().Add(time.Minute)
	b.Transfers = append(b.Transfers, transfer{Filename: "a/02.flac", State: "Completed, Errored", NextAttemptAt: &next})
	if j := summarize("/downloads", "id", r, b); j.State != "queued" {
		t.Fatalf("scheduled retry failed: %+v", j)
	}
	b.Transfers[1].NextAttemptAt = nil
	if j := summarize("/downloads", "id", r, b); j.State != "failed" {
		t.Fatalf("permanent error ignored: %+v", j)
	}
	b.Transfers[1].State = "Completed, Aborted"
	if j := summarize("/downloads", "id", r, b); j.State != "failed" {
		t.Fatalf("aborted transfer ignored: %+v", j)
	}
}

func TestBatchOwnershipAndRemovalRestart(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	p := testPlugin(t, srv)
	_, payload := seedOffer(t, p)
	answer, err := p.downloader(context.Background(), request("add", map[string]any{"file": payload, "category": "music"}))
	if err != nil {
		t.Fatal(err)
	}
	id := answer.(map[string]string)["id"]
	f.mu.Lock()
	b := f.batches[id]
	b.Options.Destination = "someone-elses-files"
	f.batches[id] = b
	f.mu.Unlock()
	if _, err := p.downloader(context.Background(), request("remove", map[string]string{"id": id})); err == nil || len(f.deleted) != 0 {
		t.Fatal("removed a batch whose destination changed")
	}
	s, err := openStore(filepath.Dir(p.store.path))
	if err != nil {
		t.Fatal(err)
	}
	p.store = s
	if !s.state.Jobs[id].Removing {
		t.Fatal("removal intent was not persisted")
	}
	f.mu.Lock()
	b.Options.Destination = destination(id)
	f.batches[id] = b
	f.mu.Unlock()
	if _, err := p.downloader(context.Background(), request("remove", map[string]string{"id": id})); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 2 {
		t.Fatalf("restart did not finish removal: %v", f.deleted)
	}
}

func TestRemoveCompletedFilesDeletesOwnedDirectory(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	p := testPlugin(t, srv)
	_, payload := seedOffer(t, p)
	answer, err := p.downloader(context.Background(), request("add", map[string]any{"file": payload, "category": "music"}))
	if err != nil {
		t.Fatal(err)
	}
	id := answer.(map[string]string)["id"]
	r := p.store.state.Jobs[id]
	r.Completed = true
	p.store.state.Jobs[id] = r
	if _, err := p.downloader(context.Background(), request("remove", map[string]any{"id": id, "delete_files": true})); err != nil {
		t.Fatal(err)
	}
	want := "/api/v0/files/downloads/directories/" + url.PathEscape(base64.StdEncoding.EncodeToString([]byte(destination(id))))
	if len(f.deleted) != 1 || f.deleted[0] != want || kept(p, id) {
		t.Fatalf("delete path %v, want %q; record %+v", f.deleted, want, p.store.state.Jobs[id])
	}
}

func TestStateFailureAndInvalidInput(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"jobs":`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := openStore(dir); err == nil {
		t.Fatal("corrupt state silently overwritten")
	}
	s, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	next := s.copy()
	next.Offers["new"] = offer{}
	s.path = filepath.Join(t.TempDir(), "missing", "state.json")
	if err := s.save(next); err == nil || len(s.state.Offers) != 0 {
		t.Fatal("failed save published unsaved state")
	}
	for _, raw := range []string{"", "file:///tmp/test", "https://user:password@host", "http://host/?key=secret", "http://host/#secret"} {
		if _, err := serverURL(raw); err == nil {
			t.Errorf("unsafe server URL accepted: %q", raw)
		}
	}
	if got, err := serverURL("http://slskd:5030/prefix/"); err != nil || got != "http://slskd:5030/prefix" {
		t.Fatalf("valid URL: %q, %v", got, err)
	}
}

func TestCredentialsNeverFollowRedirectsOrAppearInErrors(t *testing.T) {
	var received bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received = true; fmt.Fprint(w, `{}`) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL+"/?key=secret", 302) }))
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	a := api{srv.URL, "X-API-Key", "secret", client, new(atomic.Int64)}
	_, err := a.call(context.Background(), "GET", "/", nil, nil)
	if !errors.Is(err, statusError(302)) || received || strings.Contains(err.Error(), "secret") {
		t.Fatalf("credential exposure: %v, followed %v", err, received)
	}
}

func TestRSSPaging(t *testing.T) {
	answer := rss([]rssItem{{Title: "first"}, {Title: "second"}}, url.Values{"offset": {"1"}, "limit": {"1"}})
	if !strings.Contains(string(answer.Body), "second") || strings.Contains(string(answer.Body), "first") {
		t.Fatalf("page: %s", answer.Body)
	}
}

func TestConfiguredHooksPollAndStop(t *testing.T) {
	answers := make(chan map[string]json.RawMessage, 2)
	var mu sync.Mutex
	served := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v0/application" {
			if r.Header.Get("X-API-Key") != "secret" {
				t.Error("missing slskd key")
			}
			fmt.Fprint(w, `{"server":{"isLoggedIn":true}}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Error("missing HolyArrs token")
		}
		if r.Method == "POST" {
			var answer map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&answer); err != nil {
				t.Error(err)
			}
			answers <- answer
			w.WriteHeader(204)
			return
		}
		mu.Lock()
		already := served[r.URL.Path]
		served[r.URL.Path] = true
		mu.Unlock()
		if already {
			<-r.Context().Done()
			return
		}
		if strings.HasSuffix(r.URL.Path, "/releases") {
			json.NewEncoder(w).Encode(request("fetch", feedCall{"GET", "/api", "t=caps"}))
		} else {
			json.NewEncoder(w).Encode(request("health", nil))
		}
	}))
	defer srv.Close()
	t.Setenv("HOLYARRS_PLUGIN_TARGET", srv.URL)
	t.Setenv("HOLYARRS_PLUGIN_TOKEN", "token")
	t.Setenv("HOLYARRS_PLUGIN_SETTING_URL", srv.URL)
	t.Setenv("HOLYARRS_PLUGIN_SETTING_API_KEY", "secret")
	t.Setenv("HOLYARRS_PLUGIN_SETTING_DOWNLOAD_DIR", "/")
	t.Setenv("HOLYARRS_PLUGIN_DATA", t.TempDir())
	p, err := configured()
	if err != nil || p.downloadDir != "/" {
		t.Fatalf("configuration: %+v, %v", p, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	for _, hook := range []string{"releases", "downloader"} {
		wg.Add(1)
		go func() { defer wg.Done(); p.poll(ctx, hook) }()
	}
	for i := 0; i < 2; i++ {
		select {
		case answer := <-answers:
			if answer["error"] != nil || len(answer["data"]) == 0 {
				t.Errorf("hook answer: %s", answer)
			}
		case <-time.After(5 * time.Second):
			t.Error("hook did not answer")
		}
	}
	cancel()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("polls did not stop")
	}
}

func TestArtistAliasRetryWhenAlbumFindsNothing(t *testing.T) {
	var mu sync.Mutex
	texts := map[string]string{} // search id -> text
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "POST":
			var in map[string]any
			json.NewDecoder(r.Body).Decode(&in)
			texts[fmt.Sprint(in["id"])] = fmt.Sprint(in["searchText"])
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(r.URL.Path, "/responses"):
			if texts[strings.Split(r.URL.Path, "/")[4]] != "Dos Minutos" {
				fmt.Fprint(w, `[]`)
				return
			}
			fmt.Fprint(w, `[{"username":"peer","files":[{"filename":"Music\\Dos Minutos\\Valentin Alsina\\01.flac","size":100}]}]`)
		default:
			fmt.Fprint(w, `{"state":"Completed","endedAt":"2026-11-30T14:00:00Z"}`)
		}
	}))
	defer srv.Close()
	p := testPlugin(t, srv)
	p.aliases = parseAliases(" 2 minutos = Dos Minutos, 2 Minutos ; bad ; = x")
	result, err := p.release(context.Background(), request("fetch", feedCall{"GET", "/api", "t=music&artist=2+Minutos&album=2%27"}))
	if err != nil {
		t.Fatal(err)
	}
	body := string(result.(feedAnswer).Body)
	got := []string{}
	for _, v := range texts {
		got = append(got, v)
	}
	sort.Strings(got)
	// "2 Minutos" appears once: the duplicate alias is skipped.
	if !reflect.DeepEqual(got, []string{"2 Minutos", "2 Minutos 2'", "2'", "Dos Minutos"}) || strings.Count(body, "<item>") != 1 || !strings.Contains(body, "Dos Minutos - Valentin Alsina [FLAC]") {
		t.Fatalf("searches %q, feed %s", got, body)
	}
	if len(p.aliases) != 1 {
		t.Fatalf("aliases %v", p.aliases)
	}
}

func TestSearchTermsDropSymbolOnlyWords(t *testing.T) {
	for in, want := range map[string]string{
		"Depeche Mode Speak & Spell": "Depeche Mode Speak Spell",
		"Artist - Album + Live / ½":  "Artist Album Live ½",
		"2 Minutos 2'":               "2 Minutos 2'",
		"AC/DC Back in Black":        "AC/DC Back in Black",
	} {
		if got := searchTerms(in); got != want {
			t.Errorf("searchTerms(%q) = %q, want %q", in, got, want)
		}
	}
}

// slskd sets Completed before it saves the responses; only endedAt shows they are saved.
func TestSearchWaitsForSavedResponses(t *testing.T) {
	var mu sync.Mutex
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "POST":
			fmt.Fprint(w, `{}`)
		case r.Method == "DELETE":
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/responses"):
			if polls < 3 {
				fmt.Fprint(w, `[]`)
				return
			}
			fmt.Fprint(w, `[{"username":"peer","files":[{"filename":"Music\\Artist\\Album\\01.flac","size":100}]}]`)
		default:
			polls++
			if polls < 3 {
				fmt.Fprint(w, `{"state":"Completed, TimedOut","endedAt":null}`)
				return
			}
			fmt.Fprint(w, `{"state":"Completed, TimedOut","endedAt":"2026-11-30T14:00:00Z"}`)
		}
	}))
	defer srv.Close()
	r, err := testPlugin(t, srv).search(context.Background(), "Artist Album")
	if err != nil || len(r) != 1 || polls != 3 {
		t.Fatalf("responses %v, polls %d, err %v", r, polls, err)
	}
}

func TestAlbumOnlyRetryKeepsArtistFilter(t *testing.T) {
	var mu sync.Mutex
	texts := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "POST":
			var in map[string]any
			json.NewDecoder(r.Body).Decode(&in)
			texts[fmt.Sprint(in["id"])] = fmt.Sprint(in["searchText"])
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(r.URL.Path, "/responses"):
			if texts[strings.Split(r.URL.Path, "/")[4]] != "Speak And Spell" {
				fmt.Fprint(w, `[]`)
				return
			}
			fmt.Fprint(w, `[{"username":"a","files":[{"filename":"Music\\Depeche Mode\\Speak and Spell (Deluxe)\\01.flac","size":100}]},{"username":"b","files":[{"filename":"Music\\Other Band\\Speak and Spell\\01.flac","size":100}]}]`)
		default:
			fmt.Fprint(w, `{"state":"Completed","endedAt":"2026-11-30T14:00:00Z"}`)
		}
	}))
	defer srv.Close()
	result, err := testPlugin(t, srv).release(context.Background(), request("fetch", feedCall{"GET", "/api", "t=music&artist=Depeche+Mode&album=Speak+And+Spell"}))
	if err != nil {
		t.Fatal(err)
	}
	body := string(result.(feedAnswer).Body)
	if strings.Count(body, "<item>") != 1 || !strings.Contains(body, "Depeche Mode - Speak and Spell (Deluxe) [FLAC]") {
		t.Fatalf("feed %s", body)
	}
}

// slskd answers 429 to a search created while another is being created
// (seen live: "Black Celebration" was lost next to the "Depeche Mode" retry).
func TestParallelRetriesAreCreatedOneAtATime(t *testing.T) {
	var mu sync.Mutex
	creating := false
	texts := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST":
			mu.Lock()
			if creating {
				mu.Unlock()
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			creating = true
			var in map[string]any
			json.NewDecoder(r.Body).Decode(&in)
			texts = append(texts, fmt.Sprint(in["searchText"]))
			mu.Unlock()
			time.Sleep(50 * time.Millisecond)
			mu.Lock()
			creating = false
			mu.Unlock()
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(r.URL.Path, "/responses"):
			fmt.Fprint(w, `[]`)
		default:
			fmt.Fprint(w, `{"state":"Completed","endedAt":"2026-11-30T14:00:00Z"}`)
		}
	}))
	defer srv.Close()
	if _, err := testPlugin(t, srv).release(context.Background(), request("fetch", feedCall{"GET", "/api", "t=music&artist=Depeche+Mode&album=Black+Celebration"})); err != nil {
		t.Fatal(err)
	}
	sort.Strings(texts)
	if want := []string{"Black Celebration", "Depeche Mode", "Depeche Mode Black Celebration"}; !reflect.DeepEqual(texts, want) {
		t.Fatalf("searches %q, want %q", texts, want)
	}
}

// A single (or one track) in a folder of other music is offered alone, not as the folder.
func TestSingleFileInMixedFolderIsOfferedAlone(t *testing.T) {
	files := []remoteFile{
		{`Music\Various\Depeche Mode - Black Celebration.mp3`, 100},
		{`Music\Various\Other Band - Song One.mp3`, 100},
		{`Music\Various\Other Band - Song Two.mp3`, 100},
		{`Music\Depeche Mode\Black Celebration\01 Black Celebration.flac`, 100}, // the album folder stays whole
		{`Music\Depeche Mode\Black Celebration\02 Fly on the Windscreen.flac`, 100},
	}
	offers := groupOffers([]searchResponse{{Username: "peer", Files: found(files...)}}, "Depeche Mode", "Depeche Mode Black Celebration")
	got := map[string]int{}
	for _, o := range offers {
		got[o.Title] = len(o.Files)
	}
	want := map[string]int{"Depeche Mode - Black Celebration [MP3]": 1, "Depeche Mode - Black Celebration [FLAC]": 2}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("offers %v, want %v", got, want)
	}
}

func TestAlbumFolderWithLeadingYear(t *testing.T) {
	for _, folder := range []string{
		"2000 - Some Cool Band - Some Cool Album",
		"Some Cool Band - Some Cool Album (2000)",
	} {
		file := remoteFile{`Music\` + folder + `\CD1\01 Song.flac`, 100}
		offers := groupOffers([]searchResponse{{Username: "peer", Files: found(file)}}, "Some Cool Band", "Some Cool Band Some Cool Album")
		if len(offers) != 1 || offers[0].Title != "Some Cool Band - Some Cool Album (2000) [FLAC]" {
			t.Fatalf("folder %q: offers %+v", folder, offers)
		}
		if offers[0].Files[0] != file {
			t.Fatalf("remote file changed: %+v", offers[0].Files[0])
		}
	}
	// A year before the album hides it from HolyArrs; move it after the title.
	for folder, want := range map[string]string{
		`7Seconds\(1980)Socially Fucked Up`:                            "7Seconds - Socially Fucked Up (1980) [MP3]",
		`Limp Bizkit\(2009) The Unquestionable Truth II`:               "Limp Bizkit - The Unquestionable Truth II (2009) [MP3]",
		`Limp Bizkit\[2009] The Unquestionable Truth II`:               "Limp Bizkit - The Unquestionable Truth II (2009) [MP3]",
		`Limp Bizkit\2009 The Unquestionable Truth II`:                 "Limp Bizkit - The Unquestionable Truth II (2009) [MP3]",
		`Limp Bizkit\2009 - The Unquestionable Truth II`:               "Limp Bizkit - The Unquestionable Truth II (2009) [MP3]",
		`Limp Bizkit\Limp Bizkit - (2009) The Unquestionable Truth II`: "Limp Bizkit - The Unquestionable Truth II (2009) [MP3]",
		`Taylor Swift\1989 (Taylor's Version)`:                         "Taylor Swift - 1989 (Taylor's Version) [MP3]",
		`Prince\1999`:                                                  "Prince - 1999 [MP3]",
	} {
		artist, _, _ := strings.Cut(folder, `\`)
		file := remoteFile{`Music\` + folder + `\01 Song.mp3`, 100}
		offers := groupOffers([]searchResponse{{Username: "peer", Files: found(file)}}, artist, artist)
		if len(offers) != 1 || offers[0].Title != want {
			t.Fatalf("folder %q: offers %+v, want %q", folder, offers, want)
		}
	}
	// A numeric artist name alone is not a year prefix.
	file := remoteFile{`Music\2000 - Some Cool Album\01 Song.flac`, 100}
	offers := groupOffers([]searchResponse{{Username: "peer", Files: found(file)}}, "2000", "2000 Some Cool Album")
	if len(offers) != 1 || offers[0].Title != "2000 - Some Cool Album [FLAC]" {
		t.Fatalf("numeric artist: offers %+v", offers)
	}
}

// found turns files into search result files that report no quality.
func found(files ...remoteFile) []searchFile {
	out := make([]searchFile, len(files))
	for i, f := range files {
		out[i].remoteFile = f
	}
	return out
}

func TestSearchFiltersExcludeMixedFormatsAndLowBitrate(t *testing.T) {
	r := searchResponse{Username: "peer", Files: []searchFile{
		{remoteFile: remoteFile{"Music/Band/Album/01.flac", 100}},
		{remoteFile: remoteFile{"Music/Band/Album/02.mp3", 100}, BitRate: 320},
	}}
	if got := groupOffers([]searchResponse{r}, "Band", "Band Album", searchFilter{minBitrate: 256}); len(got) != 0 {
		t.Fatalf("mixed-format folder returned: %+v", got)
	}
	if got := groupOffers([]searchResponse{r}, "Band", "Band Album", searchFilter{format: "FLAC"}); len(got) != 0 {
		t.Fatalf("mixed-format folder returned for a format filter: %+v", got)
	}
	if got := groupOffers([]searchResponse{r}, "Band", "Band Album", searchFilter{}); len(got) != 2 {
		t.Fatalf("mixed-format folder without filters: %+v, want one offer per format", got)
	}
	r.Files = r.Files[1:]
	r.Files[0].BitRate = 192
	if got := groupOffers([]searchResponse{r}, "Band", "Band Album", searchFilter{minBitrate: 256}); len(got) != 0 {
		t.Fatalf("low-bitrate MP3 returned: %+v", got)
	}
}

func TestQualityTag(t *testing.T) {
	// Field names as slskd sends them.
	var responses []searchResponse
	if err := json.Unmarshal([]byte(`[{"username":"peer","files":[
		{"filename":"Music\\Band\\Album\\01 a.mp3","size":100,"bitRate":320,"isVariableBitRate":false},
		{"filename":"Music\\Band\\Album\\02 b.mp3","size":100,"bitRate":320},
		{"filename":"Music\\Band\\Album FLAC\\01 a.flac","size":900,"bitDepth":24,"sampleRate":96000},
		{"filename":"Music\\Band\\Album FLAC\\02 b.flac","size":900,"bitDepth":24,"sampleRate":96000}]}]`), &responses); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, o := range groupOffers(responses, "Band", "Band Album") {
		got[o.Title] = true
	}
	if want := map[string]bool{"Band - Album [MP3 320]": true, "Band - Album FLAC [FLAC 24bit 96kHz]": true}; !reflect.DeepEqual(got, want) {
		t.Fatalf("titles %v, want %v", got, want)
	}
	f := func(br, depth, rate int, vbr bool) searchFile {
		return searchFile{BitRate: br, BitDepth: depth, SampleRate: rate, IsVariableBitRate: vbr}
	}
	for _, tc := range []struct {
		format string
		files  []searchFile
		want   string
	}{
		{"MP3", []searchFile{f(320, 0, 0, false), f(256, 0, 0, false)}, " 256"}, // lowest file wins
		{"MP3", []searchFile{f(320, 0, 0, false), f(245, 0, 0, true)}, ""},      // VBR average says nothing
		{"MP3", []searchFile{f(320, 0, 0, false), f(0, 0, 0, false)}, ""},       // one file unknown
		{"M4A", []searchFile{f(256, 0, 0, false)}, " 256"},
		{"FLAC", []searchFile{f(0, 16, 44100, false)}, ""}, // CD quality needs no tag
		{"FLAC", []searchFile{f(0, 24, 44100, false)}, " 24bit 44.1kHz"},
		{"FLAC", []searchFile{f(0, 24, 96000, false), f(0, 16, 44100, false)}, ""}, // not every file is hi-res
		{"FLAC", []searchFile{f(0, 24, 0, false)}, ""},
	} {
		if got := qualityTag(tc.format, tc.files); got != tc.want {
			t.Errorf("qualityTag(%s, %+v) = %q, want %q", tc.format, tc.files, got, tc.want)
		}
	}
}

func TestOfflinePeerFailsAfterWaitAndCanBeAddedAgain(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}}
	posts, offline := 0, true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			if posts++; offline {
				w.WriteHeader(http.StatusNotFound)
				return
			}
		}
		f.serve(w, r)
	}))
	defer srv.Close()
	p := testPlugin(t, srv)
	_, payload := seedOffer(t, p)
	add := request("add", map[string]any{"file": payload, "category": "music"})
	answer, err := p.downloader(context.Background(), add)
	if err != nil || len(p.store.state.Jobs) != 1 || p.store.state.Jobs[answer.(map[string]string)["id"]].Sent {
		t.Fatalf("album waiting for its peer was not returned: %+v %v", answer, err)
	}
	list := func() downloadJob {
		t.Helper()
		answer, err := p.downloader(context.Background(), request("list", map[string]string{"category": "music"}))
		if err != nil || len(answer.([]downloadJob)) != 1 {
			t.Fatalf("list: %+v %v", answer, err)
		}
		return answer.([]downloadJob)[0]
	}
	if j := list(); j.State != "paused" || posts != 2 {
		t.Fatalf("recent job did not wait for its peer: %+v posts=%d", j, posts)
	}
	for id, r := range p.store.state.Jobs {
		r.Created = time.Now().Add(-peerWait).Unix() - 1
		p.store.state.Jobs[id] = r
	}
	for range 2 {
		if j := list(); j.State != "failed" || !strings.Contains(j.Detail, "offline") || posts != 3 {
			t.Fatalf("offline job kept retrying: %+v posts=%d", j, posts)
		}
	}
	if _, err := p.downloader(context.Background(), add); err != nil {
		t.Fatal(err)
	}
	if j := list(); j.State != "paused" {
		t.Fatalf("album added again did not wait for its peer: %+v", j)
	}
	offline = false
	if j := list(); j.State != "queued" || len(p.store.state.Jobs) != 1 {
		t.Fatalf("added again: %+v", j)
	}
}

func TestOnlyTracks(t *testing.T) {
	o := offer{Files: []remoteFile{
		{`A\\Album\\CD1\\01 - Intro.flac`, 1}, {`A\\Album\\CD1\\09-Mystery Reprise.flac`, 2}, {`A\\Album\\CD1\\10 - Mystery Reprise (Remix).flac`, 3},
		{`A\\Album\\CD2\\01 - Intro.flac`, 4}, {`A\\Album\\CD2\\2-02 - Artist - Who?.flac`, 5}}, Paths: []string{"CD1", "CD1", "CD1", "CD2", "CD2"}}
	for name, c := range map[string]struct {
		tracks []wantedTrack
		sizes  []int64
	}{
		"none sent":            {nil, []int64{1, 2, 3, 4, 5}},
		"one track":            {[]wantedTrack{{1, 9, "Mystery (reprise)"}}, []int64{2}},
		"two discs":            {[]wantedTrack{{2, 2, "Who?"}, {1, 9, "Mystery (reprise)"}}, []int64{2, 5}},
		"same name and number": {[]wantedTrack{{2, 1, "Intro"}}, []int64{4}},
		"only on another disc": {[]wantedTrack{{2, 9, "Mystery (reprise)"}}, []int64{1, 2, 3, 4, 5}},
		"disc not sent":        {[]wantedTrack{{0, 1, "Intro"}}, []int64{1, 2, 3, 4, 5}},
		"one track not found":  {[]wantedTrack{{1, 9, "Mystery (reprise)"}, {1, 3, "Other"}}, []int64{1, 2, 3, 4, 5}},
		"number disagrees":     {[]wantedTrack{{1, 8, "Mystery (reprise)"}}, []int64{1, 2, 3, 4, 5}},
		"no title":             {[]wantedTrack{{1, 9, ""}}, []int64{1, 2, 3, 4, 5}},
	} {
		got := onlyTracks(o, c.tracks)
		var sizes []int64
		for i, f := range got.Files {
			sizes = append(sizes, f.Size)
			if want := path.Base(path.Dir(remoteName(f.Filename))); got.Paths[i] != want {
				t.Errorf("%s: %s has path %q", name, f.Filename, got.Paths[i])
			}
		}
		if !slices.Equal(sizes, c.sizes) {
			t.Errorf("%s: kept %v, want %v", name, sizes, c.sizes)
		}
	}
}

func TestAddQueuesOnlyWantedTracks(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	p := testPlugin(t, srv)
	o := offer{Username: "peer", Title: "Artist - Album [FLAC]", Files: []remoteFile{{`Album\01 - One.flac`, 100}, {`Album\02 - Two.flac`, 200}}, Created: time.Now().Unix()}
	id := offerID(o)
	p.store.state.Offers[id] = o
	file, _ := json.Marshal(descriptor{id})
	add := func(tracks ...wantedTrack) string {
		t.Helper()
		answer, err := p.downloader(context.Background(), request("add", map[string]any{"file": file, "category": "music", "tracks": tracks}))
		if err != nil {
			t.Fatal(err)
		}
		return answer.(map[string]string)["id"]
	}
	one := add(wantedTrack{1, 2, "Two"})
	if got := f.batches[one].Transfers; len(got) != 1 || got[0].Size != 200 {
		t.Fatalf("queued %+v, want only track 2", got)
	}
	if again := add(wantedTrack{1, 2, "Two"}); again != one || f.posts != 1 {
		t.Fatalf("retry made another batch: %s posts=%d", again, f.posts)
	}
	whole := add()
	if whole == one || len(f.batches[whole].Transfers) != 2 {
		t.Fatalf("whole album reused the one-track job: %+v", f.batches[whole])
	}
	if len(p.store.state.Offers[id].Files) != 2 {
		t.Fatal("saved offer lost files")
	}
}

func TestFailedFilesAreRetriedInTheSameFolder(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}}
	loose := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v0/transfers/downloads/peer" {
			fmt.Fprintf(w, `{"directories":[{"files":[{"filename":"Music\\Artist\\Album\\02.flac","state":%q}]}]}`, loose)
			return
		}
		f.serve(w, r)
	}))
	defer srv.Close()
	p := testPlugin(t, srv)
	_, payload := seedOffer(t, p)
	answer, err := p.downloader(context.Background(), request("add", map[string]any{"file": payload, "category": "music"}))
	if err != nil {
		t.Fatal(err)
	}
	id := answer.(map[string]string)["id"]
	list := func() downloadJob {
		t.Helper()
		answer, err := p.downloader(context.Background(), request("list", map[string]string{"category": "music"}))
		if err != nil {
			t.Fatal(err)
		}
		return answer.([]downloadJob)[0]
	}
	end := func(batchID string, i int, state string, ago time.Duration) {
		at := time.Now().Add(-ago)
		f.batches[batchID].Transfers[i].State, f.batches[batchID].Transfers[i].EndedAt = state, &at
	}
	expect := func(step, state string, posts int) {
		t.Helper()
		if j := list(); j.State != state || f.posts != posts {
			t.Fatalf("%s: %+v posts=%d", step, j, f.posts)
		}
	}
	end(id, 1, "Completed, Errored", time.Hour)
	expect("other file still queued", "downloading", 1)
	end(id, 0, "Completed, Succeeded", time.Hour)
	end(id, 1, "Completed, Errored", 0)
	expect("failed just now", "queued", 1)
	end(id, 1, "Completed, Errored", time.Hour)
	loose = "InProgress"
	expect("same file downloading outside the batch", "queued", 1)
	end(id, 1, "Completed, Errored", outsideWait+time.Hour)
	expect("outside copy never ends", "failed", 1)
	loose = "Completed, Succeeded"
	f.lostReply = true
	expect("retry with a lost reply", "paused", 2)
	expect("retry found again", "queued", 2)
	batches := p.store.state.Jobs[id].Batches
	retry := batches[len(batches)-1]
	if len(batches) != 2 || retry.Destination != destination(id) || len(retry.Files) != 1 || retry.Files[0].Size != 200 {
		t.Fatalf("retry batch: %+v", batches)
	}
	end(retry.ID, 0, "Completed, Rejected", time.Hour)
	expect("second retry", "queued", 3)
	batches = p.store.state.Jobs[id].Batches
	end(batches[2].ID, 0, "Completed, Rejected", time.Hour)
	expect("no retries left", "failed", 3)
	end(batches[2].ID, 0, "Completed, Succeeded", time.Hour)
	f.directory = map[string]string{downloadDirectoryEndpoint(id): `{"files":[{"fullName":"01.flac","length":100},{"fullName":"02.flac","length":200}]}`}
	expect("retry succeeded", "finished", 3)
}

func TestCancelledFilesAreNotRetried(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	p := testPlugin(t, srv)
	_, payload := seedOffer(t, p)
	if _, err := p.downloader(context.Background(), request("add", map[string]any{"file": payload, "category": "music"})); err != nil {
		t.Fatal(err)
	}
	for _, b := range f.batches {
		b.Transfers[0].State, b.Transfers[1].State = "Completed, Succeeded", "Completed, Cancelled"
	}
	answer, err := p.downloader(context.Background(), request("list", map[string]string{"category": "music"}))
	if err != nil || answer.([]downloadJob)[0].State != "failed" || f.posts != 1 {
		t.Fatalf("cancelled file: %+v %v posts=%d", answer, err, f.posts)
	}
}

func TestRetryWaitsForAnOfflinePeer(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}}
	offline := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && offline {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.serve(w, r)
	}))
	defer srv.Close()
	p := testPlugin(t, srv)
	_, payload := seedOffer(t, p)
	answer, err := p.downloader(context.Background(), request("add", map[string]any{"file": payload, "category": "music"}))
	if err != nil {
		t.Fatal(err)
	}
	id := answer.(map[string]string)["id"]
	ended := time.Now().Add(-time.Hour)
	for _, b := range f.batches {
		for i := range b.Transfers {
			b.Transfers[i].State, b.Transfers[i].EndedAt = "Completed, Errored", &ended
		}
	}
	r := p.store.state.Jobs[id]
	r.Created = time.Now().Add(-time.Hour).Unix()
	r.Unreachable = true // saved by 0.2.7 for an album whose peer came back
	p.store.state.Jobs[id] = r
	expect := func(step, state string) {
		t.Helper()
		answer, err := p.downloader(context.Background(), request("list", map[string]string{"category": "music"}))
		if err != nil || answer.([]downloadJob)[0].State != state {
			t.Fatalf("%s: %+v %v", step, answer, err)
		}
	}
	offline = true
	expect("retry", "paused")
	expect("peer still offline", "paused")
	r = p.store.state.Jobs[id]
	r.Queued = time.Now().Add(-peerWait).Unix() - 1
	p.store.state.Jobs[id] = r
	expect("peer offline too long", "failed")
	r = p.store.state.Jobs[id]
	r.Queued, r.Unreachable = time.Now().Unix(), false
	p.store.state.Jobs[id] = r
	offline = false
	expect("peer came back", "queued")
}

func TestRemoveUnfinishedAlbumCancelsThenDeletesFiles(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}}
	denied := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if denied && r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/api/v0/files/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		f.serve(w, r)
	}))
	defer srv.Close()
	p := testPlugin(t, srv)
	_, payload := seedOffer(t, p)
	answer, err := p.downloader(context.Background(), request("add", map[string]any{"file": payload, "category": "music"}))
	if err != nil {
		t.Fatal(err)
	}
	id := answer.(map[string]string)["id"]
	remove := request("remove", map[string]any{"id": id, "delete_files": true})
	if _, err := p.downloader(context.Background(), remove); err == nil || !strings.Contains(err.Error(), "unsupported") || len(f.deleted) != 2 || !kept(p, id) {
		t.Fatalf("deletion denied: %v, deleted %v", err, f.deleted)
	}
	denied, f.deleted = false, nil
	if _, err := p.downloader(context.Background(), remove); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 3 || f.deleted[2] != downloadDirectoryEndpoint(id) || kept(p, id) {
		t.Fatalf("deleted %v", f.deleted)
	}
}

func TestRemoveCancelsOtherDiscsWhenOneBatchIsMissing(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	p := testPlugin(t, srv)
	o := offer{Username: "peer", Title: "Album", Files: []remoteFile{{`A\CD1\1.flac`, 1}, {`A\CD2\1.flac`, 2}, {`A\CD3\1.flac`, 3}}, Paths: []string{"CD1", "CD2", "CD3"}, Created: time.Now().Unix()}
	p.store.state.Offers[offerID(o)] = o
	file, _ := json.Marshal(descriptor{offerID(o)})
	answer, err := p.downloader(context.Background(), request("add", map[string]any{"file": file, "category": "music"}))
	if err != nil {
		t.Fatal(err)
	}
	id := answer.(map[string]string)["id"]
	delete(f.batches, p.store.state.Jobs[id].Batches[1].ID)
	if _, err := p.downloader(context.Background(), request("remove", map[string]any{"id": id})); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 2 || kept(p, id) {
		t.Fatalf("cancelled %v", f.deleted)
	}
}

func TestGrabAgainStartsANewDownloadWhenTheOldOneIsOver(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}, directory: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	p := testPlugin(t, srv)
	_, payload := seedOffer(t, p)
	add := func() string {
		t.Helper()
		answer, err := p.downloader(context.Background(), request("add", map[string]any{"file": payload, "category": "music"}))
		if err != nil {
			t.Fatal(err)
		}
		return answer.(map[string]string)["id"]
	}
	end := func(id, state string) {
		ended := time.Now().Add(-time.Hour)
		for i := range f.batches[id].Transfers {
			f.batches[id].Transfers[i].State, f.batches[id].Transfers[i].EndedAt = state, &ended
		}
	}
	first := add()
	end(first, "Completed, Cancelled")
	second := add()
	if second == first || f.posts != 2 {
		t.Fatalf("failed album returned again, posts %d", f.posts)
	}
	if add() != second {
		t.Fatal("album in progress queued twice")
	}
	end(second, "Completed, Succeeded")
	f.directory[downloadDirectoryEndpoint(second)] = `{"files":[{"fullName":"01.flac","length":100},{"fullName":"02.flac","length":200}]}`
	if add() != second || !p.store.state.Jobs[second].Completed || add() != second {
		t.Fatal("finished album with its files queued again")
	}
	delete(f.directory, downloadDirectoryEndpoint(second))
	if third := add(); third == first || third == second || f.posts != 3 {
		t.Fatalf("finished album without its files returned again, posts %d", f.posts)
	}
}

func TestDiscOf(t *testing.T) {
	for name, want := range map[string]int{
		`A\CD2\01 - Intro.flac`: 2, `A\Disc 03\01 - Intro.flac`: 3, `A\disk_1\2-01 Intro.flac`: 1,
		`A\2-01 - Intro.flac`: 2, `A\1.01 Intro.flac`: 1, `A\01 - Intro.flac`: 0, `A\10-20 Intro.flac`: 0, `A\2-011.flac`: 0,
	} {
		if got := discOf(remoteFile{name, 1}, 1); got != want {
			t.Errorf("%s: disc %d, want %d", name, got, want)
		}
	}
}

func TestSlowSlskdDoesNotBlockOtherWork(t *testing.T) {
	const answer = 50 * time.Millisecond
	release := make(chan struct{})
	started := make(chan struct{}, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		time.Sleep(answer)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	p := testPlugin(t, srv)
	id, _ := seedOffer(t, p)
	const albums = 40
	for range albums {
		p.store.state.Jobs[uuid()] = record{Offer: p.store.state.Offers[id], Category: "music", Sent: true}
	}
	listed := make(chan []downloadJob)
	go func() {
		a, _ := p.downloader(context.Background(), request("list", map[string]string{"category": "music"}))
		listed <- a.([]downloadJob)
	}()
	<-started
	// slskd is not answering: the first step of a grab must still work.
	payload, _ := json.Marshal(map[string]string{"method": "GET", "path": "/get/" + id})
	done := make(chan error, 1)
	go func() { _, err := p.release(context.Background(), hookJob{Op: "fetch", Payload: payload}); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("a grab waited for slskd's album status")
	}
	start := time.Now()
	close(release)
	if jobs := <-listed; len(jobs) != albums || time.Since(start) > albums*answer/2 {
		t.Fatalf("%d albums in %s", len(jobs), time.Since(start))
	}
}

func TestSameGrabTwiceAtOnceQueuesOneAlbum(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	p := testPlugin(t, srv)
	_, payload := seedOffer(t, p)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := p.downloader(context.Background(), request("add", map[string]any{"file": payload, "category": "music"})); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			p.downloader(context.Background(), request("list", map[string]string{"category": "music"}))
		}()
	}
	wg.Wait()
	if len(p.store.state.Jobs) != 1 || f.posts != 1 {
		t.Fatalf("%d albums, %d batches", len(p.store.state.Jobs), f.posts)
	}
}

func TestAlbumSavedWithoutBatchesIsStillReadAndRetried(t *testing.T) {
	f := &fakeSlskd{batches: map[string]batch{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	p := testPlugin(t, srv)
	_, payload := seedOffer(t, p)
	answer, err := p.downloader(context.Background(), request("add", map[string]any{"file": payload, "category": "music"}))
	if err != nil {
		t.Fatal(err)
	}
	id := answer.(map[string]string)["id"]
	r := p.store.state.Jobs[id]
	r.Batches = nil // as saved by the first versions
	p.store.state.Jobs[id] = r
	get := func() downloadJob {
		t.Helper()
		answer, err := p.downloader(context.Background(), request("get", map[string]string{"id": id}))
		if err != nil {
			t.Fatal(err)
		}
		return answer.(downloadJob)
	}
	if j := get(); j.State != "queued" {
		t.Fatalf("status: %+v", j)
	}
	ended := time.Now().Add(-time.Hour)
	f.batches[id].Transfers[0].State = "Completed, Succeeded"
	f.batches[id].Transfers[1].State, f.batches[id].Transfers[1].EndedAt = "Completed, Errored", &ended
	get()
	if b := p.store.state.Jobs[id].Batches; f.posts != 2 || len(b) != 2 || b[0].ID != id || b[1].Destination != destination(id) || len(b[1].Files) != 1 {
		t.Fatalf("retry: posts %d, batches %+v", f.posts, b)
	}
}

func kept(p *plugin, id string) bool { _, ok := p.store.state.Jobs[id]; return ok }

func TestRemovedAlbumsLeaveTheStateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte(`{"offers":{},"jobs":{"old":{"removed":true},"live":{"sent":true}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, remove := range []string{"", "live"} {
		s, err := openStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, old := s.state.Jobs["old"]; old || len(s.state.Jobs) != 1 {
			t.Fatalf("albums removed by an older version: %+v", s.state.Jobs)
		}
		if remove != "" {
			if err := s.saveJob(remove, record{Removed: true}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if b, _ := os.ReadFile(path); string(b) != `{"offers":{},"jobs":{}}` {
		t.Fatalf("saved %s", b)
	}
}

func TestHealthNeedsSoulseekLogin(t *testing.T) {
	body := `{"server":{"state":"Disconnected","isLoggedIn":false}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v0/application" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	p := testPlugin(t, srv)
	if _, err := p.downloader(context.Background(), request("health", nil)); err == nil || !strings.Contains(err.Error(), "Disconnected") {
		t.Fatalf("slskd without Soulseek is healthy: %v", err)
	}
	body = `{"server":{"state":"Connected, LoggedIn","isLoggedIn":true}}`
	if _, err := p.downloader(context.Background(), request("health", nil)); err != nil {
		t.Fatal(err)
	}
}

func TestWaitsUseSlskdsClock(t *testing.T) {
	for _, skew := range []time.Duration{-time.Hour, time.Hour} {
		f := &fakeSlskd{batches: map[string]batch{}}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Date", time.Now().Add(skew).UTC().Format(http.TimeFormat))
			f.serve(w, r)
		}))
		p := testPlugin(t, srv)
		_, payload := seedOffer(t, p)
		answer, err := p.downloader(context.Background(), request("add", map[string]any{"file": payload, "category": "music"}))
		if err != nil {
			t.Fatal(err)
		}
		b := f.batches[answer.(map[string]string)["id"]]
		for _, c := range []struct {
			ago   time.Duration
			state string
		}{{5 * time.Second, "queued"}, {2 * time.Minute, "failed"}} {
			ended := time.Now().Add(skew - c.ago)
			for i := range b.Transfers {
				b.Transfers[i].State, b.Transfers[i].EndedAt = "Completed, Succeeded", &ended
			}
			got, err := p.downloader(context.Background(), request("get", map[string]string{"id": b.ID}))
			if err != nil || got.(downloadJob).State != c.state {
				t.Errorf("clock off by %s, ended %s ago: %+v %v", skew, c.ago, got, err)
			}
		}
		srv.Close()
	}
}

func TestStatusShowsTimeLeftAndFailureReason(t *testing.T) {
	r := record{Offer: offer{Files: []remoteFile{{"A/1.flac", 1000}, {"A/2.flac", 1000}}}}
	for _, c := range []struct {
		transfers []transfer
		state     string
		eta       int64
		detail    string
	}{
		{[]transfer{{Filename: "A/1.flac", State: "Completed, Succeeded"}, {Filename: "A/2.flac", State: "InProgress", BytesTransferred: 399, AverageSpeed: 100}}, "downloading", 7, "downloading"},
		{[]transfer{{Filename: "A/1.flac", State: "Queued, Remotely"}, {Filename: "A/2.flac", State: "Queued, Remotely"}}, "queued", 0, "waiting"},
		{[]transfer{{Filename: "A/1.flac", State: "Completed, Succeeded"}, {Filename: "A/2.flac", State: "Completed, Rejected", Exception: "Transfer rejected:\n File not shared."}}, "failed", 0, "1 of 2 album files failed (Transfer rejected: File not shared.)"},
		{[]transfer{{Filename: "A/1.flac", State: "Completed, TimedOut"}, {Filename: "A/2.flac", State: "Completed, TimedOut"}}, "failed", 0, "2 of 2 album files failed (TimedOut)"},
	} {
		if j := summarize("/d", "id", r, batch{Transfers: c.transfers}); j.State != c.state || j.ETA != c.eta || !strings.Contains(j.Detail, c.detail) {
			t.Errorf("want %+v, got %+v", c, j)
		}
	}
	if s := failureReason(transfer{Exception: strings.Repeat("é", 400)}); len([]rune(s)) != 151 {
		t.Errorf("long reason has %d characters", len([]rune(s)))
	}
}
