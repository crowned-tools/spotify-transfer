// A fake Spotify for testing: enforces the real limits and misbehaves on purpose.
package main

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type M = map[string]any
type saved struct {
	uri string
	at  int64
	r   int
}
type pl struct {
	ID, Name, Desc, Owner string
	Public                bool
	Items                 []string
	Cover                 bool
	Uploaded              int
}
type user struct {
	ID, Name string
	Lib      map[string][]saved
	Lists    []string
}

var (
	mu    sync.Mutex
	users = map[string]*user{}
	lists = map[string]*pl{}
	clock = int64(1_700_000_000)
	calls int
	rnd   = rand.New(rand.NewSource(7))
	base  = "http://127.0.0.1:9911"
	chaos = os.Getenv("CHAOS") != ""
	nLike = 137
	codes = map[string]string{}
)

func words(s string) []string { return strings.Fields(s) }

var A = words("Paper Velvet Slow Northern Glass Late Hollow Golden Silver Quiet Distant Electric Winter Summer Broken Neon Coastal Midnight")
var B = words("Harbour Signal Motel Garden Engine Weather Letters Avenue Static Orchard Parade Windows Satellite Tides Kitchen Highway Echo Lanterns")
var C = []string{"Juniper Vale", "The Low Tides", "Mara Finch", "Oslo Arcade", "Kite Season", "DJ Pelham", "Nova Quay", "Half Moon Society", "Ines Marlow", "Cobalt Youth"}

func h(s string) int { f := fnv.New32a(); f.Write([]byte(s)); return int(f.Sum32() & 0x7fffffff) }
func obj(uri string) M {
	p := strings.Split(uri, ":")
	x := h(uri)
	im := []M{{"url": fmt.Sprintf("%s/img/%d.svg", base, x%60), "width": 300}, {"url": fmt.Sprintf("%s/img/%d.svg", base, x%60), "width": 64}}
	o := M{"id": p[2], "uri": uri, "type": p[1], "name": A[x%len(A)] + " " + B[(x/31)%len(B)]}
	switch p[1] {
	case "track":
		o["artists"], o["album"], o["is_local"] = []M{{"name": C[(x/7)%len(C)]}}, M{"images": im}, false
	case "artist":
		o["name"], o["images"] = C[x%len(C)], im
	default:
		o["images"], o["artists"] = im, []M{{"name": C[(x/7)%len(C)]}}
	}
	return o
}
func plObj(p *pl) M {
	im := []M{}
	if len(p.Items) > 0 {
		k := "auto"
		if p.Cover {
			k = "ab67706c"
		}
		im = []M{{"url": fmt.Sprintf("%s/img/%d.svg?%s", base, h(p.ID)%60, k), "width": 300}}
	}
	n := p.Owner
	if u := users[n]; u != nil {
		n = u.Name
	}
	return M{"id": p.ID, "uri": "spotify:playlist:" + p.ID, "name": p.Name, "description": p.Desc, "public": p.Public, "collaborative": false,
		"images": im, "owner": M{"id": p.Owner, "display_name": n}, "items": M{"total": len(p.Items)}}
}

func seed() {
	s := &user{ID: "old", Name: "marlow", Lib: map[string][]saved{}}
	d := &user{ID: "new", Name: "marlow two", Lib: map[string][]saved{}}
	users["old"], users["new"] = s, d
	add := func(u *user, k, t string, n int) {
		for i := 0; i < n; i++ {
			clock++
			u.Lib[k] = append(u.Lib[k], saved{fmt.Sprintf("spotify:%s:%s%04d", t, t[:2], i), clock, 0})
		}
	}
	add(s, "tracks", "track", nLike)
	add(s, "albums", "album", 23)
	add(s, "shows", "show", 4)
	add(s, "episodes", "episode", 6)
	add(s, "audiobooks", "audiobook", 2)
	add(s, "artists", "artist", 91)
	add(d, "tracks", "track", 3) // overlaps with account 1
	names := []string{"kitchen radio", "gym, but slower", "sunday drive", "rain on the A64", "2am", "for the train", "throwbacks", "study", "summer 26", "new finds", "slow mornings", "party queue", "guitar stuff", "sad ones", "warehouse", "covers", "friday", "roadworks"}
	sizes := []int{42, 118, 27, 63, 304, 15, 88, 240, 51, 7, 19, 133, 36, 22, 71, 9, 0, 100}
	for i, n := range names {
		p := &pl{ID: fmt.Sprintf("src%02d", i), Name: n, Desc: "it&#x27;s mine", Owner: "old", Public: i%2 == 0, Cover: i == 1}
		for k := 0; k < sizes[i]; k++ {
			p.Items = append(p.Items, fmt.Sprintf("spotify:track:pl%d", (i*53+k*7)%900))
		}
		if i == 0 {
			p.Items = append(p.Items, "local", p.Items[0], "spotify:episode:ep0001", "null")
		}
		lists[p.ID] = p
		s.Lists = append(s.Lists, p.ID)
		if i == 4 {
			o := &pl{ID: "other1", Name: "deep focus club", Owner: "someone", Public: true, Items: p.Items[:80]}
			sp := &pl{ID: "sp1", Name: "made for you mix", Owner: "spotify", Items: p.Items[:50]}
			lists["other1"], lists["sp1"] = o, sp
			s.Lists = append(s.Lists, "other1", "sp1")
		}
	}
	x := &pl{ID: "dstown", Name: "already here", Owner: "new", Items: []string{"spotify:track:zz"}}
	lists[x.ID] = x
	d.Lists = []string{x.ID}
	for _, n := range []string{"jordan.k", "tasha_beats"} {
		users[n] = &user{ID: n, Name: n, Lib: map[string][]saved{}}
		add(users[n], "tracks", "track", 9)
	}
}

func sorted(v []saved) []saved { // newest first; same second = no promised order
	o := append([]saved{}, v...)
	sort.SliceStable(o, func(i, j int) bool {
		if o[i].at != o[j].at {
			return o[i].at > o[j].at
		}
		return o[i].r < o[j].r
	})
	return o
}

func main() {
	if v := os.Getenv("LIKES"); v != "" {
		nLike, _ = strconv.Atoi(v)
	}
	seed()
	out := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(v)
	}
	fail := func(w http.ResponseWriter, code int, m string) {
		out(w, code, M{"error": M{"status": code, "message": m}})
	}
	http.HandleFunc("/img/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "ab67706c") {
			raw, _ := os.ReadFile("/tmp/cover.jpg")
			w.Write(raw)
			return
		}
		n, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/img/"), ".svg"))
		w.Header().Set("Content-Type", "image/svg+xml")
		q := rand.New(rand.NewSource(int64(n)))
		pal := []string{"#e8573f", "#f4b942", "#2f6f73", "#1d3557", "#efe6d8", "#7aa6c2", "#5b3a8c", "#19191c", "#c9d6a3", "#b23a5a"}
		c := func() string { return pal[q.Intn(len(pal))] }
		s := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><rect width="100" height="100" fill="%s"/>`, c())
		for i := 0; i < 4; i++ {
			if q.Intn(2) == 0 {
				s += fmt.Sprintf(`<circle cx="%d" cy="%d" r="%d" fill="%s"/>`, q.Intn(100), q.Intn(100), 10+q.Intn(38), c())
			} else {
				s += fmt.Sprintf(`<rect x="%d" y="%d" width="%d" height="%d" fill="%s"/>`, q.Intn(70), q.Intn(80), 12+q.Intn(70), 6+q.Intn(40), c())
			}
		}
		io.WriteString(w, s+"</svg>")
	})
	http.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		who := "old"
		if strings.Contains(q.Get("scope"), "modify") {
			who = "new"
		}
		if o, _ := os.ReadFile("/tmp/who"); len(o) > 0 {
			who = strings.TrimSpace(string(o))
		}
		http.Redirect(w, r, q.Get("redirect_uri")+"?code="+who+"&state="+q.Get("state"), 302)
	})
	http.HandleFunc("/api/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		who := r.Form.Get("code")
		if who == "" {
			who = strings.TrimPrefix(r.Form.Get("refresh_token"), "r-")
		}
		mu.Lock()
		calls++
		t := fmt.Sprintf("%s-%d", who, calls)
		codes[t] = who
		mu.Unlock()
		out(w, 200, M{"access_token": t, "refresh_token": "r-" + who, "expires_in": 3600})
	})
	http.HandleFunc("/dump", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		o := M{}
		for id, u := range users {
			l := M{}
			for k, v := range u.Lib {
				s := []string{}
				for _, x := range sorted(v) {
					s = append(s, x.uri)
				}
				l[k] = s
			}
			ps := []any{}
			for _, p := range u.Lists {
				ps = append(ps, lists[p])
			}
			o[id] = M{"lib": l, "lists": ps}
		}
		o["calls"] = calls
		out(w, 200, o)
	})
	http.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		body, _ := io.ReadAll(r.Body)
		u := users[codes[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]]
		if u == nil {
			fail(w, 401, "bad token")
			return
		}
		if (u.ID == "old" || u.ID == "jordan.k") && r.Method != "GET" {
			fmt.Println("!!! WRITE TO SOURCE", r.Method, r.URL)
			fail(w, 403, "insufficient scope")
			return
		}
		lost := false
		if chaos {
			switch n := rnd.Intn(100); {
			case n < 3:
				w.Header().Set("Retry-After", "1")
				fail(w, 429, "Too many requests")
				return
			case n < 4:
				w.Header().Set("Retry-After", "2")
				out(w, 429, M{"error": M{"status": 429, "message": "Too many requests", "reason": "QUOTA_EXCEEDED"}})
				return
			case n < 6:
				fail(w, 502, "bad gateway")
				return
			case n < 9:
				lost = true // does the work, then the answer gets lost
			case n < 10:
				delete(codes, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
				fail(w, 401, "The access token expired")
				return
			}
		}
		p, q := strings.TrimPrefix(r.URL.Path, "/v1"), r.URL.Query()
		ok := func(v any) {
			if lost {
				fail(w, 502, "bad gateway")
				return
			}
			if v == nil {
				w.WriteHeader(200)
				return
			}
			out(w, 200, v)
		}
		page := func(n, maxL int, f func(i int) any) {
			l, _ := strconv.Atoi(q.Get("limit"))
			o, _ := strconv.Atoi(q.Get("offset"))
			if l < 1 || l > maxL {
				fail(w, 400, "Invalid limit")
				return
			}
			it := []any{}
			for i := o; i < n && i < o+l; i++ {
				it = append(it, f(i))
			}
			var next any
			if o+l < n {
				next = "more"
			}
			ok(M{"items": it, "total": n, "next": next})
		}
		seg := strings.Split(strings.Trim(p, "/"), "/")
		switch {
		case p == "/me":
			ok(M{"id": u.ID, "display_name": u.Name, "images": []M{{"url": base + fmt.Sprintf("/img/%d.svg", len(u.Name)), "width": 300}}})
		case r.Method == "GET" && p == "/me/playlists":
			page(len(u.Lists), 50, func(i int) any { return plObj(lists[u.Lists[i]]) })
		case r.Method == "POST" && p == "/me/playlists":
			var in struct {
				Name, Description string
				Public            bool
			}
			json.Unmarshal(body, &in)
			n := &pl{ID: fmt.Sprintf("new%d", calls), Name: in.Name, Desc: in.Description, Public: in.Public, Owner: u.ID}
			lists[n.ID] = n
			u.Lists = append([]string{n.ID}, u.Lists...)
			ok(plObj(n))
		case p == "/me/following" && r.Method == "GET":
			v, l := u.Lib["artists"], 50
			i, _ := strconv.Atoi(q.Get("after"))
			it := []any{}
			for k := i; k < len(v) && k < i+l; k++ {
				it = append(it, obj(v[k].uri))
			}
			var after any
			if i+l < len(v) {
				after = strconv.Itoa(i + l)
			}
			ok(M{"artists": M{"items": it, "cursors": M{"after": after}}})
		case p == "/me/library" && r.Method == "PUT":
			us := strings.Split(q.Get("uris"), ",")
			if len(us) > 40 || len(body) > 0 {
				fail(w, 400, "Too many uris")
				return
			}
			for _, x := range us {
				if x == "spotify:playlist:sp1" || (len(us) == 1 && x == "spotify:track:tr0077") {
					fail(w, 404, "Not found")
					return
				}
				if x == "spotify:track:tr0077" {
					fail(w, 400, "Invalid uri")
					return
				}
			}
			clock++
			for _, x := range us {
				t := strings.Split(x, ":")
				if t[1] == "playlist" {
					u.Lists = append([]string{t[2]}, u.Lists...)
					continue
				}
				k, dup := t[1]+"s", false
				for _, s := range u.Lib[k] {
					dup = dup || s.uri == x
				}
				if !dup {
					u.Lib[k] = append(u.Lib[k], saved{x, clock, rnd.Int()})
				}
			}
			ok(nil)
		case len(seg) == 2 && seg[0] == "me" && r.Method == "GET":
			v := sorted(u.Lib[seg[1]])
			page(len(v), 50, func(i int) any {
				o := obj(v[i].uri)
				if seg[1] == "audiobooks" {
					return o
				}
				return M{"added_at": time.Unix(v[i].at, 0).UTC().Format(time.RFC3339), strings.TrimSuffix(seg[1], "s"): o}
			})
		case len(seg) == 3 && seg[0] == "playlists" && lists[seg[1]] != nil:
			x := lists[seg[1]]
			switch {
			case seg[2] == "items" && r.Method == "GET":
				page(len(x.Items), 100, func(i int) any {
					switch s := x.Items[i]; s {
					case "local":
						return M{"is_local": true, "item": M{"name": "demo take 3", "uri": "spotify:local:x", "is_local": true}}
					case "null":
						return M{"item": nil}
					default:
						return M{"item": obj(s), "track": obj(s)}
					}
				})
			case seg[2] == "items" && r.Method == "POST":
				var in struct{ Uris []string }
				json.Unmarshal(body, &in)
				if len(in.Uris) > 100 || x.Owner != u.ID {
					fail(w, 403, "nope")
					return
				}
				x.Items = append(x.Items, in.Uris...)
				ok(M{"snapshot_id": "s"})
			case seg[2] == "images" && r.Method == "PUT":
				x.Uploaded = len(body)
				ok(nil)
			}
		default:
			fail(w, 403, "Forbidden") // includes the removed PUT /me/tracks
		}
	})
	fmt.Println(http.ListenAndServe("127.0.0.1:9911", nil))
}
