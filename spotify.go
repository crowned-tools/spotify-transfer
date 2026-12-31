// Talking to Spotify: sign-in (OAuth with PKCE, no secret), tokens, and a careful API client.
// Endpoints are the ones Spotify lists for Personal-tier apps as of December 2026.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// overridable at build time for tests against a fake Spotify
var (
	apiBase  = "https://api.spotify.com/v1"
	authBase = "https://accounts.spotify.com"
)

const (
	redirectURI = "http://127.0.0.1:8888/callback"
	readScopes  = "playlist-read-private playlist-read-collaborative user-library-read user-follow-read user-read-playback-position"
	// account 1 is only ever asked for the read scopes, so nothing in it can be changed
	writeScopes = readScopes + " playlist-modify-public playlist-modify-private user-library-modify user-follow-modify ugc-image-upload"
)

type account struct {
	mu      sync.Mutex
	Side    string    `json:"side,omitempty"` // only in files saved by 2.0
	Label   string    `json:"label"`          // the name the user gave it
	Write   bool      `json:"write"`          // allowed to be copied to
	Dead    bool      `json:"dead"`           // needs a fresh login
	Access  string    `json:"access"`
	Refresh string    `json:"refresh"`
	Expires time.Time `json:"expires"`
	Client  string    `json:"client"`
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Image   string    `json:"image"`
}

type apiErr struct {
	Status      int
	Msg, Reason string
}

func (e *apiErr) Error() string {
	if e.Msg != "" {
		return fmt.Sprintf("spotify said %d: %s", e.Status, e.Msg)
	}
	return fmt.Sprintf("spotify said %d", e.Status)
}

func status(err error) int {
	var e *apiErr
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// errMaybe: a request that must not be blindly repeated failed without a clear answer
var errMaybe = errors.New("no clear answer from spotify")
var errSignedOut = errors.New("signed out")

var client = &http.Client{Timeout: 40 * time.Second}

func randStr(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func authorizeURL(clientID, scopes, verifier, state string) string {
	h := sha256.Sum256([]byte(verifier))
	q := url.Values{"client_id": {clientID}, "response_type": {"code"}, "redirect_uri": {redirectURI}, "scope": {scopes},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(h[:])}, "state": {state}, "show_dialog": {"true"}}
	return authBase + "/authorize?" + q.Encode()
}

type tokenResp struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	In      int    `json:"expires_in"`
	Err     string `json:"error"`
	Desc    string `json:"error_description"`
}

func tokenCall(ctx context.Context, v url.Values) (*tokenResp, error) {
	var last error
	for try := 0; try < 4; try++ {
		if try > 0 && !sleep(ctx, time.Duration(try*2)*time.Second) {
			return nil, ctx.Err()
		}
		req, _ := http.NewRequestWithContext(ctx, "POST", authBase+"/api/token", strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := client.Do(req)
		if err != nil {
			last = err
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode >= 500 || resp.StatusCode == 429 {
			last = &apiErr{Status: resp.StatusCode}
			continue
		}
		var t tokenResp
		_ = json.Unmarshal(raw, &t)
		if t.Access == "" {
			return nil, &apiErr{Status: resp.StatusCode, Msg: strings.TrimSpace(t.Err + " " + t.Desc), Reason: t.Err}
		}
		return &t, nil
	}
	return nil, last
}

func (a *account) shown() string {
	if a.Label != "" {
		return a.Label
	}
	return a.Name
}

func (a *account) take(t *tokenResp) {
	a.Access = t.Access
	if t.Refresh != "" {
		a.Refresh = t.Refresh
	}
	a.Expires = time.Now().Add(time.Duration(t.In) * time.Second)
}

// token returns a working access token; stale names one that was just refused
func (a *account) token(ctx context.Context, stale string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Access != "" && a.Access != stale && time.Until(a.Expires) > time.Minute {
		return a.Access, nil
	}
	if a.Refresh == "" {
		return "", errSignedOut
	}
	t, err := tokenCall(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {a.Refresh}, "client_id": {a.Client}})
	if err != nil {
		if s := status(err); s >= 400 && s < 500 {
			return "", errSignedOut
		}
		return "", err
	}
	a.take(t)
	go saveAccounts()
	return a.Access, nil
}

// call sends one request. Anything safe to repeat is repeated through hiccups and rate limits.
func (a *account) call(ctx context.Context, method, path string, q url.Values, body any, out any) error {
	u := apiBase + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var raw []byte
	ctype := "application/json"
	switch v := body.(type) {
	case nil:
	case []byte:
		raw, ctype = v, "image/jpeg"
	default:
		raw, _ = json.Marshal(v)
	}
	stale, hiccups, limited, refused := "", 0, 0, 0
	for {
		tok, err := a.token(ctx, stale)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(raw))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if raw != nil {
			req.Header.Set("Content-Type", ctype)
		}
		resp, err := client.Do(req)
		var data []byte
		if err == nil {
			data, err = io.ReadAll(io.LimitReader(resp.Body, 32<<20))
			resp.Body.Close()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || resp.StatusCode >= 500 {
			if method == "POST" {
				return errMaybe
			}
			if hiccups++; hiccups > 6 {
				if err != nil {
					return errors.New("can't reach spotify, check your internet")
				}
				return &apiErr{Status: resp.StatusCode, Msg: "spotify is having trouble"}
			}
			if !sleep(ctx, time.Duration(1<<min(hiccups, 5))*time.Second) {
				return ctx.Err()
			}
			continue
		}
		if resp.StatusCode < 300 {
			if out != nil && len(bytes.TrimSpace(data)) > 0 {
				return json.Unmarshal(data, out)
			}
			return nil
		}
		var e struct {
			Error struct {
				Message string `json:"message"`
				Reason  string `json:"reason"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &e) != nil && len(data) < 300 {
			e.Error.Message = strings.TrimSpace(string(data))
		}
		ae := &apiErr{resp.StatusCode, e.Error.Message, e.Error.Reason}
		switch resp.StatusCode {
		case 401:
			if refused++; refused > 2 {
				return errSignedOut
			}
			stale = tok
			continue
		case 429: // the request was refused, so even a POST is safe to send again
			secs, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			quota := ae.Reason == "QUOTA_EXCEEDED"
			if quota && secs <= 0 {
				secs = 1800
			}
			if !quota {
				if limited++; limited > 6 {
					return ae
				}
				secs = max(secs, 1<<limited)
			}
			d := time.Duration(secs+1) * time.Second
			if secs >= 20 {
				addLog("Spotify asked for a break, carrying on at %s.", time.Now().Add(d).Format("15:04"))
			}
			setWait(time.Now().Add(d), quota)
			ok := sleep(ctx, d)
			setWait(time.Time{}, false)
			if !ok {
				return ctx.Err()
			}
			continue
		}
		return ae
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// ---------------------------------------------------------------- what we read

type image struct {
	URL   string `json:"url"`
	Width int    `json:"width"`
}

type artist struct {
	Name string `json:"name"`
}

// media covers tracks, albums, artists, shows, episodes and audiobooks
type media struct {
	ID      string   `json:"id"`
	URI     string   `json:"uri"`
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Local   bool     `json:"is_local"`
	Images  []image  `json:"images"`
	Artists []artist `json:"artists"`
	Authors []artist `json:"authors"`
	Album   *struct {
		Images []image `json:"images"`
	} `json:"album"`
	Show *struct {
		Name string `json:"name"`
	} `json:"show"`
	Linked *struct {
		URI string `json:"uri"`
	} `json:"linked_from"`
}

type entry struct {
	URI, Name, By, Img, Added string
}

func pick(im []image) string { // the smallest one that still looks sharp in the list
	best, w := "", 0
	for _, i := range im {
		if best == "" || (i.Width >= 120 && (i.Width < w || w < 120)) {
			best, w = i.URL, i.Width
		}
	}
	return best
}

func (m *media) entry(added string) entry {
	e := entry{URI: m.URI, Name: m.Name, Img: pick(m.Images), Added: added}
	if m.Linked != nil && m.Linked.URI != "" { // Spotify swapped in a regional version: keep the one that was saved
		e.URI = m.Linked.URI
	}
	if e.Img == "" && m.Album != nil {
		e.Img = pick(m.Album.Images)
	}
	var by []string
	for _, a := range append(m.Artists, m.Authors...) {
		by = append(by, a.Name)
	}
	if m.Show != nil {
		by = append(by, m.Show.Name)
	}
	e.By = strings.Join(by, ", ")
	return e
}

type playlist struct {
	ID     string  `json:"id"`
	URI    string  `json:"uri"`
	Name   string  `json:"name"`
	Desc   string  `json:"description"`
	Public *bool   `json:"public"`
	Collab bool    `json:"collaborative"`
	Images []image `json:"images"`
	Owner  struct {
		ID   string `json:"id"`
		Name string `json:"display_name"`
	} `json:"owner"`
	Items  *struct{ Total int } `json:"items"`
	Tracks *struct{ Total int } `json:"tracks"` // the older name for items
}

func (p *playlist) total() int {
	if p.Items != nil {
		return p.Items.Total
	}
	if p.Tracks != nil {
		return p.Tracks.Total
	}
	return 0
}

// pages walks an offset-paged list
func pages[T any](ctx context.Context, a *account, path string, limit int, q url.Values, each func(T), tick func(done, total int)) error {
	for off := 0; ; {
		v := url.Values{"limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(off)}}
		for k, x := range q {
			v[k] = x
		}
		var r struct {
			Items []*T    `json:"items"`
			Total int     `json:"total"`
			Next  *string `json:"next"`
		}
		if err := a.call(ctx, "GET", path, v, nil, &r); err != nil {
			return err
		}
		for _, it := range r.Items {
			if it != nil {
				each(*it)
			}
		}
		off += len(r.Items)
		if tick != nil {
			tick(off, r.Total)
		}
		if len(r.Items) == 0 || r.Next == nil || *r.Next == "" {
			return nil
		}
	}
}

type savedItem struct {
	Added     string `json:"added_at"`
	Track     *media `json:"track"`
	Album     *media `json:"album"`
	Show      *media `json:"show"`
	Episode   *media `json:"episode"`
	Audiobook *media `json:"audiobook"`
	media            // audiobooks arrive unwrapped
}

func (a *account) saved(ctx context.Context, kind string, tick func(int, int)) (out []entry, local []string, err error) {
	path := map[string]string{"liked": "/me/tracks", "albums": "/me/albums", "shows": "/me/shows", "episodes": "/me/episodes", "audiobooks": "/me/audiobooks"}[kind]
	err = pages(ctx, a, path, 50, nil, func(s savedItem) {
		m := &s.media
		for _, x := range []*media{s.Track, s.Album, s.Show, s.Episode, s.Audiobook} {
			if x != nil {
				m = x
				break
			}
		}
		if m.Local {
			local = append(local, m.Name)
		} else if m.URI != "" {
			out = append(out, m.entry(s.Added))
		}
	}, tick)
	return
}

func (a *account) artists(ctx context.Context) (out []entry, err error) {
	after := ""
	for {
		q := url.Values{"type": {"artist"}, "limit": {"50"}}
		if after != "" {
			q.Set("after", after)
		}
		var r struct {
			Artists struct {
				Items   []media `json:"items"`
				Cursors struct {
					After string `json:"after"`
				} `json:"cursors"`
			} `json:"artists"`
		}
		if err = a.call(ctx, "GET", "/me/following", q, nil, &r); err != nil {
			return
		}
		for _, m := range r.Artists.Items {
			out = append(out, m.entry(""))
		}
		if after = r.Artists.Cursors.After; after == "" || len(r.Artists.Items) == 0 {
			return
		}
	}
}

func (a *account) playlists(ctx context.Context) (out []playlist, err error) {
	err = pages(ctx, a, "/me/playlists", 50, nil, func(p playlist) {
		if p.ID != "" {
			out = append(out, p)
		}
	}, nil)
	return
}

// contents returns what can be copied, in order, plus the names of what can't
func (a *account) contents(ctx context.Context, id string, tick func(int, int)) (out []entry, skipped []string, err error) {
	err = pages(ctx, a, "/playlists/"+id+"/items", 100, url.Values{"additional_types": {"track,episode"}}, func(r struct {
		Local bool   `json:"is_local"`
		Item  *media `json:"item"`
		Track *media `json:"track"`
	}) {
		m := r.Item
		if m == nil {
			m = r.Track
		}
		switch {
		case m == nil || m.URI == "":
			skipped = append(skipped, "a song spotify has removed")
		case r.Local || m.Local:
			skipped = append(skipped, m.Name+" (a file on your computer)")
		default:
			out = append(out, m.entry(""))
		}
	}, tick)
	return
}
