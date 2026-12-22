package main

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
)

type feedCall struct{ Method, Path, Query string }
type feedAnswer struct {
	Status int    `json:"status"`
	Type   string `json:"type"`
	Body   []byte `json:"body"`
}
type descriptor struct {
	OfferID string `json:"offer_id"`
}
type searchResponse struct {
	Username          string       `json:"username"`
	Files             []searchFile `json:"files"`
	HasFreeUploadSlot bool         `json:"hasFreeUploadSlot"`
	QueueLength       int64        `json:"queueLength"`
}

// searchFile is a search result file with the quality its peer reports; 0 is unknown.
// Only the embedded remoteFile is kept in offers, so state and offer IDs do not change.
type searchFile struct {
	remoteFile
	BitRate           int  `json:"bitRate"`
	IsVariableBitRate bool `json:"isVariableBitRate"`
	BitDepth          int  `json:"bitDepth"`
	SampleRate        int  `json:"sampleRate"`
}

var discFolder = regexp.MustCompile(`(?i)^(cd|disc|disk)[ _.-]*[0-9]+$`)
var leadingAlbumYear = regexp.MustCompile(`^([0-9]{4}) - (.+ - .+)$`)

// A year before the album ("Artist - (2009) Album", "[2009]", "2009 -", "2009 ") hides the album from
// HolyArrs' name parser. A bare year followed by a bracket or nothing is kept: "1989 (Taylor's Version)".
var albumLeadingYear = regexp.MustCompile(`^(.+? - )(?:\(((?:19|20)[0-9]{2})\)|\[((?:19|20)[0-9]{2})\]|((?:19|20)[0-9]{2})[ _.-])[ _.-]*([^ _.(\[-].*)$`)
var searchYear = regexp.MustCompile(`^[0-9]{4}$`)
var keyPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

func (p *plugin) release(ctx context.Context, j hookJob) (any, error) {
	if j.Op != "fetch" {
		return nil, errors.New("unsupported source operation")
	}
	var c feedCall
	if err := json.Unmarshal(j.Payload, &c); err != nil {
		return nil, errors.New("invalid source request")
	}
	if c.Method != "GET" {
		return feedAnswer{Status: 405}, nil
	}
	if id, ok := strings.CutPrefix(c.Path, "/get/"); ok {
		if !keyPattern.MatchString(id) {
			return feedAnswer{Status: 404}, nil
		}
		p.store.mu.Lock()
		_, exists := p.store.state.Offers[id]
		p.store.mu.Unlock()
		if !exists {
			return nil, errors.New("search result expired; search again")
		}
		b, _ := json.Marshal(descriptor{id})
		return feedAnswer{200, "application/json", b}, nil
	}
	if c.Path != "/api" {
		return feedAnswer{Status: 404}, nil
	}
	q, err := url.ParseQuery(c.Query)
	if err != nil {
		return nil, errors.New("invalid source query")
	}
	if q.Get("t") == "caps" {
		return feedAnswer{200, "application/xml", []byte(`<?xml version="1.0"?><caps><server title="Soulseek (slskd)"/><limits max="200" default="100"/><searching><search available="yes" supportedParams="q"/><music-search available="yes" supportedParams="q,artist,album,year"/></searching><categories><category id="3000" name="Audio"/></categories></caps>`)}, nil
	}
	if q.Get("t") != "search" && q.Get("t") != "music" {
		return nil, errors.New("only music searches are supported")
	}
	text := strings.TrimSpace(strings.Join([]string{q.Get("artist"), q.Get("album"), q.Get("q")}, " "))
	var offers []offer
	if text != "" {
		if len(text) > 500 {
			return nil, errors.New("search text is too long")
		}
		artist, album := strings.TrimSpace(q.Get("artist")), strings.TrimSpace(q.Get("album"))
		searches := []retry{{text, artist, text}}
		if artist != "" && album != "" {
			if year := strings.TrimSpace(q.Get("year")); searchYear.MatchString(year) {
				searches = append([]retry{{text + " " + year, artist, text}}, searches...)
			}
			if !commonAlbumTitle(album) && !strings.EqualFold(strings.TrimSpace(album), strings.TrimSpace(artist)) {
				searches = append(searches, retry{album, artist, text})
			}
		}
		offers, err = p.searchRetries(ctx, "", searches)
		if err != nil {
			return nil, err
		}
		// Keep the artist/alias discovery fallback when targeted searches find nothing.
		if len(offers) == 0 && artist != "" {
			var retries []retry
			for _, name := range append([]string{artist}, p.aliases[strings.ToLower(artist)]...) {
				retries = append(retries, retry{name, name, name})
			}
			if offers, err = p.searchRetries(ctx, text, retries); err != nil {
				return nil, err
			}
		}
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	next := p.store.copy()
	for id, o := range next.Offers {
		if o.Created < time.Now().Add(-30*24*time.Hour).Unix() {
			delete(next.Offers, id)
		}
	}
	// Keep the newest offers without evicting any result from this response.
	if len(next.Offers)+len(offers) > 2000 {
		ids := make([]string, 0, len(next.Offers))
		for id := range next.Offers {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return next.Offers[ids[i]].Created < next.Offers[ids[j]].Created })
		for _, id := range ids {
			if len(next.Offers)+len(offers) <= 2000 {
				break
			}
			delete(next.Offers, id)
		}
	}
	var items []rssItem
	for _, o := range offers {
		id := offerID(o)
		next.Offers[id] = o
		link := "plugin://" + pluginID + "/get/" + id
		var size int64
		for _, f := range o.Files {
			size += f.Size
		}
		items = append(items, rssItem{Title: o.Title, GUID: id, Link: link, Size: size, Category: "3000", Enclosure: enclosure{link, size, "application/json"}, Attrs: []attribute{{"category", "3000"}, {"files", fmt.Sprint(len(o.Files))}}})
	}
	if err := p.store.save(next); err != nil {
		return nil, err
	}
	return rss(items, q), nil
}

func commonAlbumTitle(album string) bool {
	name := " " + strings.Join(words(album), " ") + " "
	switch strings.TrimSpace(name) {
	case "hits", "gold", "platinum", "definitive", "the album", "greatest", "the hits", "singles", "the singles":
		return true
	}
	// shortcut: common titles use a fixed list; extend it when another broad title causes noisy searches.
	for _, common := range []string{"greatest hits", "gratest hits", "best of", "very best", "the best", "greatest songs", "greatest recordings", "essential", "collection", "anthology", "compilation", "complete recordings", "complete works", "live", "unplugged", "self titled", "untitled"} {
		if strings.Contains(name, " "+common+" ") {
			return true
		}
	}
	return false
}

// searchStop is when the plugin stops a search that still gets responses; tests shorten it.
var searchStop = 15 * time.Second

func (p *plugin) search(ctx context.Context, text string) ([]searchResponse, error) {
	id := uuid()
	defer func() {
		if p.keepSearches {
			return
		}
		// A failed POST may still have created the search; only clean up our own ID.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_, _ = p.slskd.call(cleanup, "DELETE", "/api/v0/searches/"+id, nil, nil)
	}()
	// slskd hands searchTimeout to Soulseek.NET as milliseconds (despite its docs saying seconds):
	// the search ends this long after the last response.
	p.creating.Lock()
	_, err := p.slskd.call(ctx, "POST", "/api/v0/searches", map[string]any{"id": id, "searchText": searchTerms(text), "searchTimeout": 15000, "responseLimit": 100, "fileLimit": 10000}, nil)
	p.creating.Unlock()
	if err != nil {
		return nil, err
	}
	// slskd marks a search Completed before saving its responses; endedAt is saved with them.
	// One round takes up to ~19s, so two rounds (first search, then retries) need ~40s:
	// more than HolyArrs' default 30s Source timeout. The Source needs timeout_ms 55000 (see README).
	ended := func() (bool, error) {
		var s struct {
			EndedAt *string `json:"endedAt"`
		}
		_, err := p.slskd.call(ctx, "GET", "/api/v0/searches/"+id, nil, &s)
		return s.EndedAt != nil, err
	}
	done := false
	for deadline, cancelled := time.Now().Add(searchStop), false; !done; {
		if time.Now().After(deadline) {
			if cancelled {
				break // return whatever slskd has saved
			}
			// Stopping the search makes slskd save the responses collected so far.
			if _, err := p.slskd.call(ctx, "PUT", "/api/v0/searches/"+id, nil, nil); err != nil {
				return nil, err
			}
			deadline, cancelled = time.Now().Add(4*time.Second), true
		}
		if !sleep(ctx, time.Second) {
			return nil, ctx.Err()
		}
		if done, err = ended(); err != nil {
			return nil, err
		}
	}
	var responses []searchResponse
	_, err = p.slskd.call(ctx, "GET", "/api/v0/searches/"+id+"/responses", nil, &responses)
	return responses, err
}

type retry struct{ search, artist, match string }

// searchRetries runs one slskd search per retry in parallel, so they fit the hook deadline.
func (p *plugin) searchRetries(ctx context.Context, skip string, retries []retry) ([]offer, error) {
	type result struct {
		offers []offer
		err    error
	}
	ch, n := make(chan result), 0
	seenName := map[string]bool{"": true, strings.ToLower(skip): true}
	for _, rt := range retries {
		if seenName[strings.ToLower(rt.search)] || len(rt.search) > 500 {
			continue
		}
		seenName[strings.ToLower(rt.search)] = true
		n++
		go func() {
			r, err := p.search(ctx, rt.search)
			ch <- result{groupOffers(r, rt.artist, rt.match, searchFilter{p.audioFormat, p.minBitrate}), err}
		}()
	}
	var out []offer
	var firstErr error
	seen := map[string]bool{}
	for range n {
		r := <-ch
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
		for _, o := range r.offers {
			if id := offerID(o); !seen[id] {
				seen[id] = true
				out = append(out, o)
			}
		}
	}
	if len(out) == 0 {
		return nil, firstErr
	}
	bestFirst(out)
	if p.maxReleases > 0 && len(out) > p.maxReleases {
		out = out[:p.maxReleases]
	}
	return out, nil
}

// searchTerms drops words with no letter or number: Soulseek requires every word,
// so "Speak & Spell" would miss folders named "Speak and Spell".
func searchTerms(text string) string {
	var keep []string
	for _, w := range strings.Fields(text) {
		if strings.IndexFunc(w, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) >= 0 {
			keep = append(keep, w)
		}
	}
	return strings.Join(keep, " ")
}

func remoteName(s string) string { return strings.ReplaceAll(s, `\`, "/") }

func audioFormat(filename string) string {
	switch strings.ToLower(path.Ext(remoteName(filename))) {
	case ".flac":
		return "FLAC"
	case ".mp3":
		return "MP3"
	case ".m4a":
		return "M4A"
	case ".ogg", ".oga":
		return "OGG"
	case ".opus":
		return "OPUS"
	case ".wav":
		return "WAV"
	case ".aiff", ".aif":
		return "AIFF"
	}
	return ""
}

func validFile(f remoteFile) bool {
	n := remoteName(f.Filename)
	if f.Size <= 0 || f.Size > 1<<40 || len(n) > 2000 || audioFormat(n) == "" {
		return false
	}
	for _, c := range n {
		if unicode.IsControl(c) {
			return false
		}
	}
	for _, part := range strings.Split(n, "/") {
		if part == ".." || part == "." {
			return false
		}
	}
	base := path.Base(n)
	return base != "/" && base != "."
}

func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func containsWords(haystack, needle string) bool {
	set := map[string]bool{}
	for _, w := range words(haystack) {
		set[w] = true
	}
	for _, w := range words(needle) {
		if !set[w] {
			return false
		}
	}
	return true
}

type searchFilter struct {
	format     string
	minBitrate int
}

func groupOffers(responses []searchResponse, artist, text string, filters ...searchFilter) []offer {
	filter := searchFilter{}
	if len(filters) != 0 {
		filter = filters[0]
	}
	groups := map[string]offer{}
	reported := map[string]searchFile{} // username + filename
	folderFormats := map[string]map[string]bool{}
	for _, r := range responses {
		if strings.TrimSpace(r.Username) == "" || len(r.Username) > 500 || strings.IndexFunc(r.Username, unicode.IsControl) >= 0 {
			continue
		}
		for _, sf := range r.Files {
			f := sf.remoteFile
			if !validFile(f) {
				continue
			}
			reported[r.Username+"\x00"+f.Filename] = sf
			dir := path.Dir(remoteName(f.Filename))
			if dir == "." || dir == "/" {
				continue
			}
			albumDir := dir
			if discFolder.MatchString(path.Base(dir)) {
				albumDir = path.Dir(dir)
				dir = path.Dir(dir)
			}
			format := audioFormat(f.Filename)
			folder := r.Username + "\x00" + albumDir
			if folderFormats[folder] == nil {
				folderFormats[folder] = map[string]bool{}
			}
			folderFormats[folder][format] = true
			key := r.Username + "\x00" + dir + "\x00" + format
			o := groups[key]
			if o.Username == "" {
				title := leadingAlbumYear.ReplaceAllString(path.Base(albumDir), "$2 ($1)")
				if artist != "" && !containsWords(title, artist) {
					title = artist + " - " + title
				}
				title = albumLeadingYear.ReplaceAllString(title, "$1$5 ($2$3$4)")
				o = offer{Username: r.Username, Title: title, Created: time.Now().Unix(), free: r.HasFreeUploadSlot, queue: r.QueueLength}
			}
			o.Files = append(o.Files, f)
			groups[key] = o
		}
	}
	tag := func(username string, files []remoteFile) string {
		var rs []searchFile
		for _, f := range files {
			rs = append(rs, reported[username+"\x00"+f.Filename])
		}
		format := audioFormat(files[0].Filename)
		return " [" + format + qualityTag(format, rs) + "]"
	}
	var out []offer
	for _, o := range groups {
		dir := path.Dir(remoteName(o.Files[0].Filename))
		if discFolder.MatchString(path.Base(dir)) {
			dir = path.Dir(dir)
		}
		filtered := filter.format != "" || filter.minBitrate > 0
		if filtered && len(folderFormats[o.Username+"\x00"+dir]) != 1 || filter.format != "" && !strings.EqualFold(filter.format, audioFormat(o.Files[0].Filename)) {
			continue
		}
		sort.Slice(o.Files, func(i, j int) bool { return o.Files[i].Filename < o.Files[j].Filename })
		if filter.minBitrate > 0 && audioFormat(o.Files[0].Filename) == "MP3" {
			ok := true
			for _, f := range o.Files {
				q := reported[o.Username+"\x00"+f.Filename]
				if q.BitRate == 0 || q.BitRate < filter.minBitrate {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
		}
		seen, unique := map[string]bool{}, []remoteFile{}
		textSeen := ""
		collision := false
		seenPaths := map[string]bool{}
		var paths []string
		for _, f := range o.Files {
			if len(unique) > 0 && unique[len(unique)-1].Filename == f.Filename {
				continue
			}
			base := strings.ToLower(path.Base(remoteName(f.Filename)))
			if seen[base] && !discFolder.MatchString(path.Base(path.Dir(remoteName(f.Filename)))) {
				collision = true
				break
			}
			seen[base] = true
			dir := path.Dir(remoteName(f.Filename))
			if discFolder.MatchString(path.Base(dir)) {
				dir = path.Base(dir)
			} else {
				dir = ""
			}
			if seenPaths[dir+"/"+base] {
				continue
			}
			seenPaths[dir+"/"+base] = true
			paths = append(paths, dir)
			unique = append(unique, f)
			textSeen += " " + remoteName(f.Filename)
		}
		// Duplicate paths within a remote folder cannot be represented safely.
		if collision || len(unique) == 0 || len(unique) > 1000 || !containsWords(textSeen, text) {
			continue
		}
		var match []remoteFile
		for _, f := range unique {
			if containsWords(remoteName(f.Filename), text) {
				match = append(match, f)
			}
		}
		// A few matching files in a folder of others (a single, or one track in a
		// mix folder) are offered alone, so a grab does not take the whole folder.
		if len(match) > 0 && 2*len(match) < len(unique) {
			for _, f := range match {
				name := remoteName(f.Filename)
				title := strings.TrimSuffix(path.Base(name), path.Ext(name))
				if artist != "" && !containsWords(title, artist) {
					title = artist + " - " + title
				}
				out = append(out, offer{Username: o.Username, Title: title + tag(o.Username, []remoteFile{f}), Created: o.Created, Files: []remoteFile{f}, free: o.free, queue: o.queue})
			}
			continue
		}
		o.Files = unique
		o.Paths = paths
		o.Title += tag(o.Username, unique)
		out = append(out, o)
	}
	bestFirst(out)
	return out
}

// bestFirst puts FLAC before other formats, then peers that can send now, then shorter queues,
// so that the limit on releases drops the least useful ones.
func bestFirst(offers []offer) {
	rank := func(b bool) int {
		if b {
			return 0
		}
		return 1
	}
	flac := func(o offer) int { return rank(audioFormat(o.Files[0].Filename) == "FLAC") }
	slices.SortFunc(offers, func(a, b offer) int {
		return cmp.Or(cmp.Compare(flac(a), flac(b)), cmp.Compare(rank(a.free), rank(b.free)),
			cmp.Compare(a.queue, b.queue), cmp.Compare(offerID(a), offerID(b)))
	})
}

// qualityTag gives the quality every file reports, in words HolyArrs reads from a title:
// " 320" for constant-bitrate lossy, " 24bit 96kHz" for hi-res lossless, else "".
// A variable bitrate is left out: its average cannot tell V0 from V2.
func qualityTag(format string, files []searchFile) string {
	bitRate, depth, rate, vbr := 0, 0, 0, false
	for i, f := range files {
		if i == 0 || f.BitRate < bitRate {
			bitRate = f.BitRate
		}
		if i == 0 || f.BitDepth < depth {
			depth = f.BitDepth
		}
		if i == 0 || f.SampleRate < rate {
			rate = f.SampleRate
		}
		vbr = vbr || f.IsVariableBitRate
	}
	switch format {
	case "FLAC", "WAV", "AIFF":
		if depth > 0 && rate > 0 && (depth >= 24 || rate > 48000) {
			return fmt.Sprintf(" %dbit %gkHz", depth, float64(rate)/1000)
		}
	default:
		if bitRate > 0 && !vbr {
			return fmt.Sprintf(" %d", bitRate)
		}
	}
	return ""
}

type attribute struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}
type enclosure struct {
	URL    string `xml:"url,attr"`
	Length int64  `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}
type rssItem struct {
	Title     string      `xml:"title"`
	GUID      string      `xml:"guid"`
	Link      string      `xml:"link"`
	Size      int64       `xml:"size"`
	Category  string      `xml:"category"`
	Enclosure enclosure   `xml:"enclosure"`
	Attrs     []attribute `xml:"torznab:attr"`
}

func rss(items []rssItem, q url.Values) feedAnswer {
	offset, limit := 0, 100
	fmt.Sscan(q.Get("offset"), &offset)
	fmt.Sscan(q.Get("limit"), &limit)
	offset = min(max(offset, 0), len(items))
	limit = min(max(limit, 1), 200)
	v := struct {
		XMLName   xml.Name  `xml:"rss"`
		Version   string    `xml:"version,attr"`
		Namespace string    `xml:"xmlns:torznab,attr"`
		Title     string    `xml:"channel>title"`
		Items     []rssItem `xml:"channel>item"`
	}{Version: "2.0", Namespace: "http://torznab.com/schemas/2015/feed", Title: "Soulseek (slskd)", Items: items[offset:min(offset+limit, len(items))]}
	b, err := xml.Marshal(v)
	if err != nil {
		return feedAnswer{Status: 500}
	}
	return feedAnswer{200, "application/xml", append([]byte(xml.Header), b...)}
}
