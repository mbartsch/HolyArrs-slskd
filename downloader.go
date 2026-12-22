package main

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed holyarrs-plugin.json
var pluginManifest []byte

var uuidPattern = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

type transfer struct {
	ID               string     `json:"id"`
	BatchID          string     `json:"batchId"`
	Filename         string     `json:"filename"`
	Size             int64      `json:"size"`
	BytesTransferred int64      `json:"bytesTransferred"`
	AverageSpeed     float64    `json:"averageSpeed"`
	State            string     `json:"state"`
	Exception        string     `json:"exception"`
	NextAttemptAt    *time.Time `json:"nextAttemptAt"`
	EndedAt          *time.Time `json:"endedAt"`
}
type batch struct {
	ID        string     `json:"id"`
	Username  string     `json:"username"`
	Transfers []transfer `json:"transfers"`
	Options   struct {
		Destination string `json:"destination"`
	} `json:"options"`
}
type file struct {
	Name     string
	Size     int64
	Progress float64
}
type downloadJob struct {
	ID, Name, Category, SavePath, ContentPath string
	Size                                      int64
	Progress                                  float64
	Speed, ETA                                int64 // bytes per second, and seconds left or 0 if unknown
	State, Detail                             string
	Files                                     []file
	AddedAt                                   int64
}

// peerWait is how long an album, or a retry of its files, waits for an offline peer before it fails.
const peerWait = 10 * time.Minute

type wantedTrack struct {
	Disc   int    `json:"disc"`
	Number int    `json:"number"`
	Title  string `json:"title"`
}

// onlyTracks keeps the offer's files for the wanted tracks. Unless every track has exactly
// one file with its number and title, the offer stays whole: a wrong guess loses a track.
func onlyTracks(o offer, tracks []wantedTrack) offer {
	if len(tracks) == 0 {
		return o
	}
	keep := map[int]bool{}
	for _, t := range tracks {
		hit := -1
		for i, f := range o.Files {
			if !isTrack(f, t) {
				continue
			}
			if hit >= 0 {
				return o
			}
			hit = i
		}
		if hit < 0 || keep[hit] {
			return o
		}
		keep[hit] = true
	}
	files, paths := []remoteFile{}, []string(nil)
	for i, f := range o.Files {
		if keep[i] {
			files = append(files, f)
			if i < len(o.Paths) {
				paths = append(paths, o.Paths[i])
			}
		}
	}
	o.Files, o.Paths = files, paths
	return o
}

var discTrack = regexp.MustCompile(`^([0-9]{1,2})[-.]([0-9]{2})([^0-9]|$)`)

// discOf gives the disc in the file's path ("CD2/01 - Intro.flac" or "2-01 Intro.flac"), or 0.
func discOf(f remoteFile, number int) int {
	name := remoteName(f.Filename)
	if dir := path.Base(path.Dir(name)); discFolder.MatchString(dir) {
		n, _ := strconv.Atoi(strings.TrimLeft(dir, "CDISKcdisk _.-"))
		return n
	}
	if m := discTrack.FindStringSubmatch(path.Base(name)); m != nil {
		if n, _ := strconv.Atoi(m[2]); n == number {
			n, _ = strconv.Atoi(m[1])
			return n
		}
	}
	return 0
}

// isTrack reports whether the file name ends in the track's title, with its number before it,
// and is not on another disc.
func isTrack(f remoteFile, t wantedTrack) bool {
	if disc := discOf(f, t.Number); disc > 0 && t.Disc > 0 && disc != t.Disc {
		return false
	}
	base := path.Base(remoteName(f.Filename))
	name, title := words(strings.TrimSuffix(base, path.Ext(base))), words(t.Title)
	before := len(name) - len(title)
	return len(title) > 0 && before > 0 && slices.Equal(name[before:], title) &&
		slices.ContainsFunc(name[:before], func(w string) bool { n, err := strconv.Atoi(w); return err == nil && n == t.Number })
}

// Failed files are queued again this often, and this long after they failed.
const (
	maxRetries = 2
	retryWait  = time.Minute
	// outsideWait is how long after the failure a copy downloading outside the batch may take.
	// HolyArrs never times out a queued album itself.
	outsideWait = 24 * time.Hour
)

func destination(id string) string { return "holyarrs/" + id }

func (p *plugin) downloader(ctx context.Context, j hookJob) (any, error) {
	if j.Op == "health" {
		var app struct {
			Server struct {
				State      string `json:"state"`
				IsLoggedIn bool   `json:"isLoggedIn"`
			} `json:"server"`
		}
		if _, err := p.slskd.call(ctx, "GET", "/api/v0/application", nil, &app); err != nil {
			return nil, err
		}
		if !app.Server.IsLoggedIn {
			return nil, fmt.Errorf("slskd is not logged in to Soulseek (%s); check its connection and Soulseek account", app.Server.State)
		}
		var manifest struct {
			Version string `json:"version"`
		}
		if err := json.Unmarshal(pluginManifest, &manifest); err != nil || manifest.Version == "" {
			return nil, errors.New("invalid embedded plugin manifest version")
		}
		return map[string]string{"version": "slskd plugin " + manifest.Version}, nil
	}
	var in struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Category    string `json:"category"`
		File        []byte `json:"file"`
		Stopped     bool   `json:"stopped"`
		DeleteFiles bool   `json:"delete_files"`
		// Tracks are the tracks HolyArrs still needs; no HolyArrs release sends them yet.
		Tracks []wantedTrack `json:"tracks"`
	}
	if err := json.Unmarshal(j.Payload, &in); err != nil {
		return nil, errors.New("invalid downloader request")
	}
	switch j.Op {
	case "add":
		if in.Stopped {
			return nil, errors.New("slskd cannot add a paused album")
		}
		var d descriptor
		if len(in.File) > 1024 || json.Unmarshal(in.File, &d) != nil || !keyPattern.MatchString(d.OfferID) {
			return nil, errors.New("invalid Soulseek release descriptor")
		}
		return p.add(ctx, d, in.Category, in.Tracks)
	case "list":
		return p.list(ctx, in.Category), nil
	case "get", "remove", "pause", "resume":
		defer p.lockJob(in.ID)()
		r, ok := p.store.current().Jobs[in.ID]
		if !ok || !uuidPattern.MatchString(in.ID) {
			return nil, errors.New("download not found")
		}
		if j.Op == "get" {
			return p.job(ctx, in.ID, r)
		}
		if j.Op == "pause" || j.Op == "resume" {
			return nil, errors.New("slskd has no per-album pause/resume API; manage transfers in slskd")
		}
		return nil, p.remove(ctx, in.ID, r, in.DeleteFiles)
	default:
		return nil, errors.New("unsupported downloader operation")
	}
}

// lockJob keeps other operations off one download while slskd is asked about it, and returns the unlock.
// Read the record after locking. The rest of the plugin stays free while slskd is slow.
func (p *plugin) lockJob(id string) func() {
	l, _ := p.jobLocks.LoadOrStore(id, new(sync.Mutex))
	l.(*sync.Mutex).Lock()
	return l.(*sync.Mutex).Unlock
}

func (p *plugin) add(ctx context.Context, d descriptor, category string, tracks []wantedTrack) (any, error) {
	p.adding.Lock()
	defer p.adding.Unlock()
	saved := p.store.current()
	o, ok := saved.Offers[d.OfferID]
	o = onlyTracks(o, tracks)
	for id, r := range saved.Jobs {
		if r.OfferID != d.OfferID || r.Category != category || ok && !slices.Equal(r.Offer.Files, o.Files) {
			continue
		}
		if found, err := p.addAgain(ctx, id); found || err != nil {
			return map[string]string{"id": id}, err
		}
	}
	if !ok {
		return nil, errors.New("search result expired; search again")
	}
	id := uuid()
	defer p.lockJob(id)()
	r := record{Offer: o, OfferID: d.OfferID, Category: category, Created: time.Now().Unix()}
	if err := p.store.saveJob(id, r); err != nil {
		return nil, err
	}
	// An offline peer (404) is no error: the saved album waits for it, so HolyArrs has to follow it.
	if err := p.ensureBatch(ctx, id, r); err != nil && !errors.Is(err, statusError(404)) {
		return nil, err
	}
	return map[string]string{"id": id}, nil
}

// addAgain continues an album that is grabbed again. It reports false if that needs a new download.
func (p *plugin) addAgain(ctx context.Context, id string) (bool, error) {
	defer p.lockJob(id)()
	r, ok := p.store.current().Jobs[id]
	if r.Removing {
		return false, errors.New("album removal is still pending; retry removal first")
	}
	if !ok || r.Sent && p.over(ctx, id, r) {
		return false, nil
	}
	if r.Unreachable { // asked again: wait for the peer once more
		r.Queued, r.Unreachable = time.Now().Unix(), false
		if err := p.store.saveJob(id, r); err != nil {
			return false, err
		}
	}
	if err := p.ensureBatch(ctx, id, r); err != nil && !errors.Is(err, statusError(404)) {
		return false, err
	}
	return true, nil
}

// list asks slskd about several albums at once: one after another, a slow slskd runs out the hook's time.
func (p *plugin) list(ctx context.Context, category string) []downloadJob {
	var wg sync.WaitGroup
	var mu sync.Mutex
	out, slots := []downloadJob{}, make(chan struct{}, 8)
	for id, r := range p.store.current().Jobs {
		if r.Category != category {
			continue
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			defer p.lockJob(id)()
			r, ok := p.store.current().Jobs[id]
			if !ok { // removed meanwhile
				return
			}
			job, err := p.job(ctx, id, r)
			if err != nil {
				// Keep the job visible without triggering replacement while its status is unavailable.
				job = summarize(p.downloadDir, id, r, batch{})
				job.State, job.Detail = "paused", "error: could not read slskd job status: "+err.Error()
			}
			mu.Lock()
			out = append(out, job)
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

// batchesOf gives the album's batches; one saved before multi-disc support has a single batch under its own ID.
func batchesOf(id string, r record) []batchRecord {
	if len(r.Batches) == 0 {
		return []batchRecord{{ID: id, Destination: destination(id), Files: r.Offer.Files}}
	}
	return r.Batches
}

func (p *plugin) ensureBatch(ctx context.Context, id string, r record) error {
	if r.Sent {
		return nil
	}
	if len(r.Batches) == 0 {
		groups := map[string][]remoteFile{}
		for i, f := range r.Offer.Files {
			rel := ""
			if i < len(r.Offer.Paths) {
				rel = r.Offer.Paths[i]
			}
			destinationPath := destination(id)
			if rel != "" {
				destinationPath = path.Join(destinationPath, rel)
			}
			groups[destinationPath] = append(groups[destinationPath], f)
		}
		for dest, files := range groups {
			batchID := id
			if len(groups) > 1 {
				batchID = uuid()
			}
			r.Batches = append(r.Batches, batchRecord{ID: batchID, Destination: dest, Files: files})
		}
		if err := p.store.saveJob(id, r); err != nil {
			return err
		}
	}
	for _, br := range r.Batches {
		_, err := p.readBatchRecord(ctx, id, br, r)
		if err != nil && !errors.Is(err, statusError(404)) {
			return err
		}
		if err != nil {
			request := map[string]any{"id": br.ID, "username": r.Offer.Username, "files": br.Files, "options": map[string]string{"destination": br.Destination}}
			_, err = p.slskd.call(ctx, "POST", "/api/v0/transfers/downloads/batches", request, nil)
			if err != nil && !errors.Is(err, statusError(409)) {
				return err
			}
			// A timed-out previous add may have created this batch. Never enqueue under another id.
			if _, err = p.readBatchRecord(ctx, id, br, r); err != nil {
				return err
			}
		}
	}
	r.Sent, r.Unreachable = true, false
	return p.store.saveJob(id, r)
}

func (p *plugin) readBatchRecord(ctx context.Context, jobID string, br batchRecord, r record) (batch, error) {
	if !uuidPattern.MatchString(br.ID) || !strings.HasPrefix(br.Destination, destination(jobID)+"/") && br.Destination != destination(jobID) {
		return batch{}, errors.New("saved slskd batch identity or destination is invalid")
	}
	var b batch
	_, err := p.slskd.call(ctx, "GET", "/api/v0/transfers/downloads/batches/"+br.ID, nil, &b)
	if err != nil {
		return b, err
	}
	if b.ID != br.ID || b.Username != r.Offer.Username || b.Options.Destination != br.Destination {
		return b, errors.New("slskd batch identity or destination changed; refusing to use it")
	}
	expected := map[string]int64{}
	for _, f := range br.Files {
		expected[f.Filename] = f.Size
	}
	seen := map[string]bool{}
	for _, t := range b.Transfers {
		size, ok := expected[t.Filename]
		if !uuidPattern.MatchString(t.ID) || t.BatchID != br.ID || !ok || size != t.Size || seen[t.Filename] {
			return b, errors.New("slskd batch contains unexpected transfers; refusing to use it")
		}
		seen[t.Filename] = true
	}
	return b, nil
}

func (p *plugin) job(ctx context.Context, id string, r record) (downloadJob, error) {
	if r.Completed && !r.Removing {
		b := batch{}
		for _, f := range r.Offer.Files {
			b.Transfers = append(b.Transfers, transfer{Filename: f.Filename, State: "Completed, Succeeded"})
		}
		return summarize(p.downloadDir, id, r, b), nil
	}
	if !r.Sent && !r.Removing {
		if !r.Unreachable {
			err := p.ensureBatch(ctx, id, r)
			if err != nil && (!errors.Is(err, statusError(404)) || time.Since(time.Unix(max(r.Created, r.Queued), 0)) < peerWait) {
				return downloadJob{}, err
			}
			if err != nil {
				r = p.store.current().Jobs[id] // ensureBatch may have saved its batches
				r.Unreachable = true
				if err := p.store.saveJob(id, r); err != nil {
					return downloadJob{}, err
				}
			}
		}
		if r.Unreachable {
			job := summarize(p.downloadDir, id, r, batch{})
			job.State, job.Detail = "failed", "Soulseek peer is offline or blocked by slskd; pick another release"
			return job, nil
		}
	}
	batches, err := p.readBatches(ctx, id, r)
	if err != nil {
		if !errors.Is(err, statusError(404)) {
			return downloadJob{}, err
		}
		job := summarize(p.downloadDir, id, r, batch{})
		job.State, job.Detail = "failed", "slskd batch is missing; check slskd history retention"
		return job, nil
	}
	combined := combineBatches(batches)
	job := summarize(p.downloadDir, id, r, combined)
	if job.State == "failed" && !r.Removing {
		return p.retryFailed(ctx, id, r, combined, job)
	}
	if job.State == "finished" && !r.Completed {
		missing, err := p.missingFiles(ctx, id, job)
		if err != nil {
			return downloadJob{}, err
		}
		if missing > 0 {
			// slskd records transfer success before moving the file into downloads.
			moveDeadline := p.slskd.now().Add(-time.Minute)
			for _, t := range combined.Transfers {
				if t.EndedAt != nil && t.EndedAt.After(moveDeadline) {
					job.State, job.Detail = "queued", "waiting for slskd to place completed files in the album download folder"
					return job, nil
				}
			}
			job.State = "failed"
			job.Detail = fmt.Sprintf("slskd reported success but %d of %d files are missing or incomplete in the album download folder", missing, len(job.Files))
			return job, nil
		}
		r.Completed = true
		if err := p.store.saveJob(id, r); err != nil {
			return downloadJob{}, err
		}
	}
	return job, nil
}

// missingFiles counts the job's files that are not complete in its download folder.
func (p *plugin) missingFiles(ctx context.Context, id string, job downloadJob) (int, error) {
	var dir downloadDirectory
	_, err := p.slskd.call(ctx, "GET", downloadDirectoryEndpoint(id)+"?recursive=true", nil, &dir)
	if err != nil && !errors.Is(err, statusError(404)) {
		return 0, err
	}
	files := make(map[string]int64)
	for _, f := range dir.Files {
		files[remoteName(f.FullName)] = f.Length
	}
	missing := 0
	for _, f := range job.Files {
		if files[f.Name] != f.Size {
			missing++
		}
	}
	return missing, nil
}

// over reports whether a queued album failed, or finished and has since lost files, so that
// grabbing it again needs a new download. If slskd cannot tell, the album is kept.
func (p *plugin) over(ctx context.Context, id string, r record) bool {
	job, err := p.job(ctx, id, r)
	if err != nil || job.State != "finished" {
		return err == nil && job.State == "failed"
	}
	missing, err := p.missingFiles(ctx, id, job)
	return err == nil && missing > 0
}

// retryFailed queues an album's failed files again in a new batch with the same folder.
// slskd's own Retry button and its restart drop the batch, so their files land elsewhere.
func (p *plugin) retryFailed(ctx context.Context, id string, r record, b batch, job downloadJob) (downloadJob, error) {
	if r.Retries >= maxRetries {
		return job, nil
	}
	last := map[string]transfer{}
	for _, t := range b.Transfers {
		last[t.Filename] = t
	}
	failed := map[string]bool{}
	active, recent, giveUp := false, false, job
	var ended time.Time // of the last failure
	for _, f := range r.Offer.Files {
		t, ok := last[f.Filename]
		switch {
		case strings.Contains(t.State, "Succeeded"):
		case ok && !gaveUp(t):
			active = true
		case strings.Contains(t.State, "Cancelled"): // someone stopped it in slskd
			return job, nil
		default:
			failed[f.Filename] = true
			recent = recent || t.EndedAt != nil && p.slskd.now().Sub(*t.EndedAt) < retryWait
			if t.EndedAt != nil && t.EndedAt.After(ended) {
				ended = *t.EndedAt
			}
		}
	}
	job.State, job.Detail = "queued", fmt.Sprintf("%d album files failed; the plugin will try them again", len(failed))
	if active {
		job.State = "downloading"
	}
	if active || recent {
		return job, nil
	}
	// slskd skips a file it is already downloading, so wait for a copy started outside the batch.
	var user struct {
		Directories []struct{ Files []transfer }
	}
	_, err := p.slskd.call(ctx, "GET", "/api/v0/transfers/downloads/"+url.PathEscape(r.Offer.Username), nil, &user)
	if err != nil && !errors.Is(err, statusError(404)) {
		return downloadJob{}, err
	}
	for _, d := range user.Directories {
		for _, t := range d.Files {
			if failed[t.Filename] && !strings.Contains(t.State, "Completed") {
				if !ended.IsZero() && p.slskd.now().Sub(ended) > outsideWait {
					giveUp.Detail = "another slskd download of the same files did not end in 24 hours; pick another release"
					return giveUp, nil
				}
				job.Detail = "waiting for another slskd download of the same files to end"
				return job, nil
			}
		}
	}
	r.Batches = slices.Clone(batchesOf(id, r))
	again := map[string][]remoteFile{}
	for _, br := range r.Batches {
		for _, f := range br.Files {
			if failed[f.Filename] {
				again[br.Destination] = append(again[br.Destination], f)
				delete(failed, f.Filename)
			}
		}
	}
	for dest, files := range again {
		r.Batches = append(r.Batches, batchRecord{ID: uuid(), Destination: dest, Files: files})
	}
	r.Retries++
	r.Queued, r.Unreachable = time.Now().Unix(), false
	r.Sent = false // ensureBatch creates the new batches, also after a restart
	if err := p.store.saveJob(id, r); err != nil {
		return downloadJob{}, err
	}
	return job, p.ensureBatch(ctx, id, r)
}

// gaveUp reports whether a transfer ended without success and slskd will not try it again.
func gaveUp(t transfer) bool {
	return t.NextAttemptAt == nil && !strings.Contains(t.State, "Succeeded") && slices.ContainsFunc(
		[]string{"Completed", "Errored", "Cancelled", "Rejected", "TimedOut", "Aborted"},
		func(s string) bool { return strings.Contains(t.State, s) })
}

// slskd answers ?recursive=true with every file in one flat list; FullName holds its path below the directory.
type downloadDirectory struct {
	Files []struct {
		FullName string
		Length   int64
	}
}

func downloadDirectoryEndpoint(id string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(destination(id)))
	return "/api/v0/files/downloads/directories/" + url.PathEscape(encoded)
}

func (p *plugin) readBatches(ctx context.Context, id string, r record) ([]batch, error) {
	var out []batch
	seen := map[string]bool{}
	for _, br := range batchesOf(id, r) {
		if seen[br.ID] {
			return nil, errors.New("saved slskd batch identity is duplicated")
		}
		seen[br.ID] = true
		b, err := p.readBatchRecord(ctx, id, br, r)
		if r.Removing && errors.Is(err, statusError(404)) {
			continue // the other batches still have to be cancelled
		}
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

func combineBatches(bs []batch) batch {
	out := batch{}
	for _, b := range bs {
		out.Transfers = append(out.Transfers, b.Transfers...)
	}
	return out
}

func summarize(root, id string, r record, b batch) downloadJob {
	folder := path.Join(root, destination(id))
	j := downloadJob{ID: id, Name: r.Offer.Title, Category: r.Category, SavePath: folder, ContentPath: folder, AddedAt: r.Created, State: "queued", Files: []file{}}
	byName := map[string]transfer{}
	for _, t := range b.Transfers {
		byName[t.Filename] = t
	}
	var bytes int64
	done, failed, active, missing, reason := 0, 0, 0, 0, ""
	for i, f := range r.Offer.Files {
		t, ok := byName[f.Filename]
		j.Size += f.Size
		transferred := min(max(t.BytesTransferred, 0), f.Size)
		if strings.Contains(t.State, "Succeeded") {
			transferred = f.Size
			done++
		} else if gaveUp(t) {
			if failed++; reason == "" {
				reason = failureReason(t)
			}
		} else if t.NextAttemptAt == nil && strings.Contains(t.State, "InProgress") {
			active++
		}
		if !ok {
			missing++
		}
		bytes += transferred
		if t.AverageSpeed > 0 && t.AverageSpeed < 1<<40 && !strings.Contains(t.State, "Completed") {
			j.Speed += int64(t.AverageSpeed)
		}
		name := path.Base(remoteName(f.Filename))
		if i < len(r.Offer.Paths) && r.Offer.Paths[i] != "" {
			name = path.Join(r.Offer.Paths[i], name)
		}
		j.Files = append(j.Files, file{Name: name, Size: f.Size, Progress: float64(transferred) / float64(f.Size)})
	}
	if j.Size > 0 {
		j.Progress = float64(bytes) / float64(j.Size)
	}
	if j.Speed > 0 {
		j.ETA = (j.Size - bytes + j.Speed - 1) / j.Speed
	}
	switch {
	case r.Removing:
		j.State = "failed"
		j.Detail = "removal interrupted; remove again to finish"
	case done == len(r.Offer.Files) && done > 0:
		j.State = "finished"
		j.Detail = "all album files downloaded"
	case missing > 0:
		j.State = "failed"
		j.Detail = fmt.Sprintf("slskd did not queue %d of %d files; album is incomplete", missing, len(r.Offer.Files))
	case failed > 0:
		j.State = "failed"
		j.Detail = fmt.Sprintf("%d of %d album files failed (%s); pick another release", failed, len(r.Offer.Files), reason)
	case active > 0:
		j.State = "downloading"
		j.Detail = "downloading from Soulseek peer"
	default:
		j.Detail = "waiting for Soulseek peer or slskd retry"
	}
	return j
}

// failureReason is slskd's error for a failed transfer, or else its final state ("Rejected").
func failureReason(t transfer) string {
	s := strings.Join(strings.Fields(t.Exception), " ")
	if s == "" {
		s = strings.TrimPrefix(t.State, "Completed, ")
	}
	if r := []rune(s); len(r) > 150 {
		s = string(r[:150]) + "…"
	}
	return s
}

func (p *plugin) remove(ctx context.Context, id string, r record, deleteFiles bool) error {
	if r.Completed && deleteFiles {
		if _, err := p.readBatches(ctx, id, r); err != nil {
			return err
		}
	}
	if !r.Completed {
		r.Removing = true
		if err := p.store.saveJob(id, r); err != nil {
			return err
		}
		batches, err := p.readBatches(ctx, id, r)
		if err != nil && !errors.Is(err, statusError(404)) {
			return err
		}
		if summarize(p.downloadDir, id, record{Offer: r.Offer}, combineBatches(batches)).State == "finished" {
			batches = nil
		}
		for _, b := range batches {
			for _, t := range b.Transfers {
				endpoint := "/api/v0/transfers/downloads/" + url.PathEscape(r.Offer.Username) + "/" + t.ID + "?remove=true"
				if _, err := p.slskd.call(ctx, "DELETE", endpoint, nil, nil); err != nil && !errors.Is(err, statusError(404)) {
					return err
				}
			}
		}
	}
	if deleteFiles { // after cancelling, so slskd adds no more files
		if _, err := p.slskd.call(ctx, "DELETE", downloadDirectoryEndpoint(id), nil, nil); err != nil && !errors.Is(err, statusError(404)) {
			return err
		}
	}
	r.Removed, r.Removing = true, false
	return p.store.saveJob(id, r)
}
