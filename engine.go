// The copy itself: look at both libraries, work out what's missing, add it in the right order, check it.
// Nothing is ever deleted from either account.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"image/jpeg"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

var kinds = []string{"playlists", "albums", "artists", "shows", "audiobooks", "episodes", "liked"} // liked last: it is the slow one

var stepS = "1100" // ms between single saves: Spotify dates them to the second, and that date is the order

func step() time.Duration { n, _ := strconv.Atoi(stepS); return time.Duration(n) * time.Millisecond }

type library struct {
	lists     map[string][]entry
	playlists []playlist
	local     []string
	at        time.Time
}

type cat struct {
	ID     string `json:"id"`
	Total  int    `json:"total"`
	Have   int    `json:"have"` // already on account 2
	Done   int    `json:"done"`
	Failed int    `json:"failed"`
	On     bool   `json:"on"`
	State  string `json:"state"` // "", now, done
}

type plRow struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Img    string `json:"img"`
	By     string `json:"by"` // set when someone else made it
	Total  int    `json:"total"`
	On     bool   `json:"on"`
	Status string `json:"status"` // "", now, ok, have, failed, check
	Detail string `json:"detail"`
}

func scanLibrary(ctx context.Context, a *account, side string) (*library, error) {
	l := &library{lists: map[string][]entry{}}
	set := func(f string, x ...any) { setScan(side, fmt.Sprintf(f, x...)) }
	defer setScan(side, "")
	var err error
	set("reading playlists")
	if l.playlists, err = a.playlists(ctx); err != nil {
		return nil, err
	}
	for _, k := range []string{"liked", "albums", "shows", "episodes", "audiobooks"} {
		name := map[string]string{"liked": "liked songs", "shows": "podcasts"}[k]
		if name == "" {
			name = k
		}
		set("reading %s", name)
		es, local, err := a.saved(ctx, k, func(d, t int) {
			if t > 50 {
				set("reading %s, %d of %d", name, d, t)
			}
		})
		if err != nil {
			if s := status(err); s >= 400 && s < 500 && k != "liked" && k != "albums" { // not offered in every country
				addLog("Spotify wouldn't list %s (%v), leaving them out.", name, err)
				continue
			}
			return nil, err
		}
		l.lists[k], l.local = es, append(l.local, local...)
	}
	set("reading artists")
	if l.lists["artists"], err = a.artists(ctx); err != nil {
		return nil, err
	}
	l.at = time.Now()
	return l, nil
}

func uriSet(es []entry) map[string]bool {
	m := make(map[string]bool, len(es))
	for _, e := range es {
		m[e.URI] = true
	}
	return m
}

// missing lists what account 2 lacks, oldest first, so adding it in turn rebuilds the order
func missing(src, dst []entry) []entry {
	have, out := uriSet(dst), []entry{}
	for _, e := range slices.Backward(src) {
		if !have[e.URI] {
			have[e.URI] = true
			out = append(out, e)
		}
	}
	return out
}

// ---------------------------------------------------------------- which playlist became which

type job struct {
	path string
	Map  map[string]string `json:"playlists"`
}

func openJob(src, dst string) *job {
	safe := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	j := &job{path: filepath.Join(dataDir, "copy-"+safe(src)+"-"+safe(dst)+".json"), Map: map[string]string{}}
	if raw, err := os.ReadFile(j.path); err == nil {
		_ = json.Unmarshal(raw, j)
	}
	if j.Map == nil {
		j.Map = map[string]string{}
	}
	return j
}

func (j *job) set(a, b string) { j.Map[a] = b; writeJSON(j.path, j) }

// ---------------------------------------------------------------- the run

type runner struct {
	ctx      context.Context
	src, dst *account
	from, to *library
	job      *job
	exact    bool
	refusals int
}

var errRefused = errors.New("spotify keeps refusing changes to account 2")

func (r *runner) note(err error) error { // stop early instead of failing a thousand times
	if err == nil {
		r.refusals = 0
	} else if s := status(err); s == 403 {
		if r.refusals++; r.refusals >= 8 {
			return errRefused
		}
	}
	return nil
}

func fatal(err error) bool { // problems no amount of moving on will fix
	s := status(err)
	return errors.Is(err, context.Canceled) || errors.Is(err, errSignedOut) || errors.Is(err, errRefused) || (err != nil && !errors.Is(err, errMaybe) && s == 0) || s == 429 || s >= 500
}

func (r *runner) save(uris ...string) error {
	return r.dst.call(r.ctx, "PUT", "/me/library", url.Values{"uris": {strings.Join(uris, ",")}}, nil, nil)
}

func (r *runner) saveAll(kind string, todo []entry, ordered bool) error {
	size := 40 // Spotify's limit per request
	if ordered {
		size = 1
	}
	next := time.Now()
	for i := 0; i < len(todo); {
		batch := todo[i:min(i+size, len(todo))]
		if !sleep(r.ctx, time.Until(next)) {
			return r.ctx.Err()
		}
		next = time.Now().Add(step())
		showNow(batch[len(batch)-1])
		uris := make([]string, len(batch))
		for k, e := range batch {
			uris[k] = e.URI
		}
		err := r.save(uris...)
		if err != nil && fatal(err) {
			return err
		}
		if err != nil && len(batch) > 1 { // one bad apple: go through these singly
			if err := r.saveAll(kind, batch, true); err != nil {
				return err
			}
			i += len(batch)
			continue
		}
		if e := r.note(err); e != nil {
			return e
		}
		if err != nil {
			addLog("✗ Couldn't add %s (%v)", batch[0].Name, err)
			bump(kind, 0, 1)
		} else {
			bump(kind, len(batch), 0)
		}
		i += len(batch)
	}
	return nil
}

// dated tries the older request that also carries each song's original date. Spotify still honours it for
// some apps; it is tested on one song first and only used if the date really stuck.
func (r *runner) dated(todo []entry) (rest []entry, err error) {
	type stamp struct {
		ID    string `json:"id"`
		Added string `json:"added_at"`
	}
	put := func(es []entry) error {
		var st []stamp
		for _, e := range es {
			st = append(st, stamp{strings.TrimPrefix(e.URI, "spotify:track:"), e.Added})
		}
		return r.dst.call(r.ctx, "PUT", "/me/tracks", nil, map[string]any{"timestamped_ids": st}, nil)
	}
	if len(todo) < 5 || todo[0].Added == "" {
		return todo, nil
	}
	if err := put(todo[:1]); err != nil {
		if fatal(err) {
			return todo, err
		}
		return todo, nil
	}
	bump("liked", 1, 0)
	stuck := false
	for _, off := range []int{0, max(0, len(r.to.lists["liked"])+1-50)} {
		var pg struct {
			Items []savedItem `json:"items"`
		}
		if err := r.dst.call(r.ctx, "GET", "/me/tracks", url.Values{"limit": {"50"}, "offset": {strconv.Itoa(off)}}, nil, &pg); err != nil {
			return todo[1:], err
		}
		for _, s := range pg.Items {
			stuck = stuck || (s.Track != nil && s.Track.URI == todo[0].URI && s.Added == todo[0].Added)
		}
	}
	if !stuck {
		return todo[1:], nil
	}
	addLog("Spotify accepts original dates here, so liked songs keep theirs.")
	for i := 1; i < len(todo); i += 50 {
		b := todo[i:min(i+50, len(todo))]
		showNow(b[len(b)-1])
		if err := put(b); err != nil {
			if fatal(err) {
				return todo[i:], err
			}
			return todo[i:], nil
		}
		bump("liked", len(b), 0)
		if !sleep(r.ctx, step()/2) {
			return todo[i:], r.ctx.Err()
		}
	}
	return nil, nil
}

func same(a, b []entry) bool {
	return len(a) == len(b) && startsWith(a, b)
}

func startsWith(a, b []entry) bool { // a begins with b
	if len(b) > len(a) {
		return false
	}
	for i := range b {
		// another country can get another edition of the same song
		if a[i].URI != b[i].URI && (a[i].Name != b[i].Name || a[i].By != b[i].By) {
			return false
		}
	}
	return true
}

func (r *runner) create(p *playlist) (string, error) {
	desc := strings.Join(strings.Fields(html.UnescapeString(p.Desc)), " ")
	name := p.Name
	if strings.TrimSpace(name) == "" {
		name = "Untitled"
	}
	pub := p.Public != nil && *p.Public && !p.Collab
	body := map[string]any{"name": name, "public": pub, "collaborative": p.Collab}
	if desc != "" {
		body["description"] = desc
	}
	for try := 0; ; try++ {
		var np playlist
		err := r.dst.call(r.ctx, "POST", "/me/playlists", nil, body, &np)
		if err == nil && np.ID != "" {
			return np.ID, nil
		}
		if err == nil {
			err = errMaybe
		}
		if !errors.Is(err, errMaybe) || try >= 3 {
			return "", err
		}
		// it may have been made anyway: look before making another
		if !sleep(r.ctx, 3*time.Second) {
			return "", r.ctx.Err()
		}
		now, err := r.dst.playlists(r.ctx)
		if err != nil {
			return "", err
		}
		known := map[string]bool{}
		for _, q := range r.to.playlists {
			known[q.ID] = true
		}
		for _, id := range r.job.Map {
			known[id] = true
		}
		for _, q := range now {
			if q.Owner.ID == r.dst.ID && q.Name == name && q.total() == 0 && !known[q.ID] {
				return q.ID, nil
			}
		}
	}
}

// fill adds want to the playlist from position `have` on, and proves the result matches
func (r *runner) fill(row int, id string, want []entry, have int) (bool, error) {
	for try := 0; ; try++ {
		var err error
		for have < len(want) && err == nil {
			b := want[have:min(have+100, len(want))]
			uris := make([]string, len(b))
			for i, e := range b {
				uris[i] = e.URI
			}
			showNow(b[0])
			if err = r.dst.call(r.ctx, "POST", "/playlists/"+id+"/items", nil, map[string]any{"uris": uris}, nil); err == nil {
				have += len(b)
				rowSet(row, "now", fmt.Sprintf("%d of %d", have, len(want)))
			}
		}
		if err != nil && !errors.Is(err, errMaybe) {
			return false, err
		}
		if d := time.Duration(try) * 2 * time.Second; d > 0 || err != nil {
			if !sleep(r.ctx, max(d, 4*time.Second)) {
				return false, r.ctx.Err()
			}
		}
		got, _, rerr := r.dst.contents(r.ctx, id, nil)
		if rerr != nil {
			return false, rerr
		}
		if same(want, got) {
			return true, nil
		}
		if try >= 4 {
			return false, nil
		}
		if startsWith(want, got) && (err != nil || try >= 3) {
			have = len(got) // carry on from what really arrived
		}
	}
}

func (r *runner) cover(p *playlist, id string) {
	if len(p.Images) == 0 || !strings.Contains(p.Images[0].URL, customCover) {
		return // automatic covers make themselves
	}
	req, err := http.NewRequestWithContext(r.ctx, "GET", p.Images[0].URL, nil)
	if err != nil {
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil || resp.StatusCode != 200 {
		return
	}
	for q := 90; len(raw) > 190_000 || q == 90 && !bytes.HasPrefix(raw, []byte{0xff, 0xd8}); q -= 15 { // 256 KB once encoded
		im, err := jpeg.Decode(bytes.NewReader(raw))
		if err != nil || q < 30 {
			return
		}
		var b bytes.Buffer
		_ = jpeg.Encode(&b, im, &jpeg.Options{Quality: q})
		raw = b.Bytes()
	}
	if err := r.dst.call(r.ctx, "PUT", "/playlists/"+id+"/images", nil, []byte(base64.StdEncoding.EncodeToString(raw)), nil); err != nil && r.ctx.Err() == nil {
		addLog("%s: copied, but its cover picture wasn't accepted.", p.Name)
	}
}

var customCover = "ab67706c" // how Spotify's own picture links mark an uploaded cover

func (r *runner) onePlaylist(i int, p *playlist) (string, string, error) {
	mine := p.Owner.ID == r.src.ID
	if !mine {
		if slices.ContainsFunc(r.to.playlists, func(q playlist) bool { return q.ID == p.ID }) {
			return "have", "", nil
		}
		uri := p.URI
		if uri == "" {
			uri = "spotify:playlist:" + p.ID
		}
		if err := r.save(uri); err != nil {
			if fatal(err) {
				return "", "", err
			}
			if p.Owner.ID == "spotify" {
				return "failed", "made by spotify just for account 1", nil
			}
			return "failed", "spotify wouldn't let account 2 follow it", r.note(err)
		}
		return "ok", "followed", r.note(nil)
	}

	want, skipped, err := r.src.contents(r.ctx, p.ID, func(d, t int) {
		if t > 100 {
			rowSet(i, "now", fmt.Sprintf("reading %d of %d", d, t))
		}
	})
	if err != nil {
		if fatal(err) {
			return "", "", err
		}
		return "failed", "couldn't be read: " + err.Error(), nil
	}
	detail := ""
	if n := len(skipped); n > 0 {
		detail = fmt.Sprintf("%d couldn't be copied, see the log", n)
		for _, s := range skipped {
			addLog("%s: left out %s", p.Name, s)
		}
	}
	if len(want) > 0 && len(p.Images) > 0 {
		showNow(entry{Name: p.Name, By: fmt.Sprintf("%d songs", len(want)), Img: pick(p.Images)})
	}

	id, have, resumed := r.job.Map[p.ID], 0, false
	if id != "" { // copied before, maybe partly
		if !slices.ContainsFunc(r.to.playlists, func(q playlist) bool { return q.ID == id }) {
			id = "" // deleted from account 2 since
		} else {
			got, _, err := r.dst.contents(r.ctx, id, nil)
			switch {
			case err != nil && fatal(err):
				return "", "", err
			case err != nil:
				id = ""
			case same(want, got):
				return "have", detail, nil
			case startsWith(want, got):
				have, resumed = len(got), true
			default:
				return "check", "changed on account 2 since it was copied, left alone", nil
			}
		}
	}
	if id == "" { // the same playlist may already be there from another copy
		taken := map[string]bool{}
		for _, v := range r.job.Map {
			taken[v] = true
		}
		for k := range r.to.playlists {
			q := &r.to.playlists[k]
			if q.Owner.ID != r.dst.ID || q.Name != p.Name || taken[q.ID] || q.total() != len(want) || len(want) == 0 {
				continue
			}
			got, _, err := r.dst.contents(r.ctx, q.ID, nil)
			if err != nil && fatal(err) {
				return "", "", err
			}
			if err == nil && same(want, got) {
				r.job.set(p.ID, q.ID)
				return "have", detail, nil
			}
		}
		for _, q := range r.to.playlists { // an empty one left by a stop at just the wrong moment
			if id == "" && q.Owner.ID == r.dst.ID && q.Name == p.Name && q.total() == 0 && !taken[q.ID] {
				id = q.ID
			}
		}
		if id == "" {
			id, err = r.create(p)
		}
		if err != nil {
			if fatal(err) {
				return "", "", err
			}
			return "failed", err.Error(), r.note(err)
		}
		_ = r.note(nil)
		r.job.set(p.ID, id)
	}
	ok, err := r.fill(i, id, want, have)
	if err != nil {
		if fatal(err) {
			return "", "", err
		}
		return "failed", err.Error(), r.note(err)
	}
	if !resumed || have == 0 {
		r.cover(p, id)
	}
	if !ok {
		return "check", "spotify's copy doesn't match yet, have a look", nil
	}
	return "ok", detail, nil
}

func (r *runner) allPlaylists() error {
	// bottom of the list first: each new one lands on top, so the finished list reads the same
	for i, p := range slices.Backward(r.from.playlists) {
		if r.ctx.Err() != nil {
			return r.ctx.Err()
		}
		if !rowOn(i) {
			continue
		}
		rowSet(i, "now", "")
		t0 := time.Now()
		st, detail, err := r.onePlaylist(i, &p)
		if err != nil {
			rowSet(i, "", "")
			return err
		}
		rowSet(i, st, detail)
		switch st {
		case "failed":
			addLog("✗ %s: %s", p.Name, detail)
			bump("playlists", 0, 1)
		case "check":
			addLog("? %s: %s", p.Name, detail)
			bump("playlists", 1, 0)
		default:
			if st == "ok" {
				addLog("✓ %s", p.Name)
				if !sleep(r.ctx, step()-time.Since(t0)) {
					return r.ctx.Err()
				}
			}
			bump("playlists", 1, 0)
		}
	}
	return nil
}

// checkOrder compares liked songs on both sides once everything is in
func (r *runner) checkOrder(before map[string]bool) error {
	setPhase("checking the order")
	got, _, err := r.dst.saved(r.ctx, "liked", nil)
	if err != nil {
		return err
	}
	r.to.lists["liked"] = got
	src, dst := r.from.lists["liked"], uriSet(got)
	in := uriSet(src)
	keep := func(es []entry, ok map[string]bool) (out []entry) {
		for _, e := range es {
			if ok[e.URI] && !before[e.URI] {
				out = append(out, e)
			}
		}
		return
	}
	a, b := keep(src, dst), keep(got, in)
	old := 0
	for u := range in {
		if before[u] {
			old++
		}
	}
	note := ""
	switch {
	case !same(a, b):
		note = "liked songs are in, but the order isn't identical"
	case old > 0:
		note = fmt.Sprintf("liked songs in the same order, except %d that were already there", old)
	default:
		note = "liked songs checked, same order"
	}
	addLog("%s.", strings.ToUpper(note[:1])+note[1:])
	setNote(note)
	return nil
}

func (r *runner) run() error {
	for _, k := range kinds {
		if !catOn(k) {
			continue
		}
		setPhase(map[string]string{"liked": "liked songs", "shows": "podcasts"}[k], k)
		catState(k, "now")
		var err error
		if k == "playlists" {
			err = r.allPlaylists()
		} else {
			before := uriSet(r.to.lists[k])
			todo := missing(r.from.lists[k], r.to.lists[k])
			if len(todo) > 0 {
				if k == "liked" && r.exact {
					todo, err = r.dated(todo)
				}
				if err == nil {
					// artists carry no dates, so there is no order to keep
					err = r.saveAll(k, todo, r.exact && k != "artists")
				}
				if err == nil && k == "liked" {
					err = r.checkOrder(before)
				}
			}
		}
		if err != nil {
			catState(k, "")
			return err
		}
		catState(k, "done")
	}
	return nil
}
