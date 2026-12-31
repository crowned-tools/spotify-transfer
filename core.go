// Spotify Transfer: app state, sign-in flow, settings and the local API behind the interface.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	appPortS = "47831"
	dataName = "SpotifyTransfer"
	buildID  = "2.1.0"
)

const (
	appName   = "Spotify Transfer"
	dashboard = "https://developer.spotify.com/dashboard"
)

//go:embed ui
var uiFS embed.FS

type browser interface {
	Navigate(u string)
	Eval(js string) (string, error) // js must return a string
	Layout(browserMode bool)        // true: slim bar on top, web page below
	ClearCookies()
	Awake(on bool) // keep the PC from sleeping
	Show()
	Notify(title, text string)
	Quit()
}

var b browser

type Config struct {
	ClientID string          `json:"clientId"`
	Quick    bool            `json:"quick"`
	Off      map[string]bool `json:"off"`  // kinds left out
	Skip     map[string]bool `json:"skip"` // playlists left out
	Src      string          `json:"src"`  // the accounts last picked
	Dst      string          `json:"dst"`
}

type Now struct {
	N    int    `json:"n"`
	Name string `json:"name"`
	By   string `json:"by"`
	Img  string `json:"img"`
}

var (
	mu      sync.Mutex
	cfg     Config
	dataDir string

	saved   = []*account{}          // every account that has been logged in, newest last
	acc     = map[string]*account{} // which of them are on each side
	libs    = map[string]*library{}
	scans   = map[string]string{}
	issues  = map[string]string{} // per side: "", "notadded", or a sentence
	logs    = []string{}
	cats    = map[string]*cat{}
	rows    []plRow
	rowsVer int
	now     Now
	phase   string
	note    string
	runErr  string
	ended   string // "", done, stopped, error
	busy    bool
	started time.Time
	waitTo  time.Time
	quota   bool
	cancel  context.CancelFunc

	barMode, barHint string // setup, login-src, login-dst
	pending          *login
)

type login struct {
	side, verifier, state, url string
	ln                         net.Listener
}

func setupData() {
	base, err := os.UserConfigDir()
	if err != nil {
		base = os.TempDir()
	}
	dataDir = filepath.Join(base, dataName)
	_ = os.MkdirAll(dataDir, 0700)
}

func writeJSON(path string, v any) {
	raw, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return
	}
	writeFile(path, raw)
}

func writeFile(path string, raw []byte) { // whole file or nothing, even if the power goes
	tmp := path + ".tmp"
	if os.WriteFile(tmp, raw, 0600) == nil && os.Rename(tmp, path) != nil {
		_ = os.WriteFile(path, raw, 0600)
	}
}

func loadConfig() {
	if raw, err := os.ReadFile(filepath.Join(dataDir, "config.json")); err == nil {
		_ = json.Unmarshal(raw, &cfg)
	}
	if cfg.Off == nil {
		cfg.Off = map[string]bool{}
	}
	if cfg.Skip == nil {
		cfg.Skip = map[string]bool{}
	}
	if raw, err := os.ReadFile(filepath.Join(dataDir, "accounts.bin")); err == nil {
		if raw, err = unseal(raw); err == nil {
			_ = json.Unmarshal(raw, &saved)
		}
	}
	for _, a := range saved {
		if a.Side == "src" && cfg.Src == "" { // from 2.0, which only knew two accounts
			cfg.Src = a.ID
		} else if a.Side == "dst" && cfg.Dst == "" {
			cfg.Dst = a.ID
		}
		a.Write, a.Side = a.Write || a.Side == "dst", ""
	}
	if a := findAccount(cfg.Src); a != nil && !a.Dead {
		acc["src"] = a
	}
	if a := findAccount(cfg.Dst); a != nil && !a.Dead && a.Write && cfg.Dst != cfg.Src {
		acc["dst"] = a
	}
	rebuild()
}

func findAccount(id string) *account { // call with mu held
	for _, a := range saved {
		if a.ID == id {
			return a
		}
	}
	return nil
}

// useLocked puts a saved account on one side (nil clears it)
func useLocked(side string, a *account) {
	id := ""
	if a == nil {
		delete(acc, side)
	} else {
		acc[side], id = a, a.ID
	}
	if side == "src" {
		cfg.Src = id
	} else {
		cfg.Dst = id
	}
	delete(libs, side)
	issues[side], ended, note, runErr = "", "", "", ""
	saveConfigLocked()
	rebuild()
}

func saveConfigLocked() { writeJSON(filepath.Join(dataDir, "config.json"), cfg) }

var saveMu sync.Mutex

func saveAccounts() {
	saveMu.Lock()
	defer saveMu.Unlock()
	mu.Lock()
	live, as := append([]*account{}, saved...), []*account{}
	for _, a := range live { // names and flags are guarded by mu, tokens by the account's own lock
		as = append(as, &account{Client: a.Client, ID: a.ID, Name: a.Name, Image: a.Image, Label: a.Label, Write: a.Write, Dead: a.Dead})
	}
	mu.Unlock()
	for i, a := range live {
		a.mu.Lock()
		as[i].Access, as[i].Refresh, as[i].Expires = a.Access, a.Refresh, a.Expires
		a.mu.Unlock()
	}
	raw, _ := json.Marshal(as)
	if raw, err := seal(raw); err == nil {
		writeFile(filepath.Join(dataDir, "accounts.bin"), raw)
	}
}

// ---------------------------------------------------------------- small state helpers

func addLog(f string, a ...any) {
	mu.Lock()
	defer mu.Unlock()
	logs = append(logs, time.Now().Format("15:04:05")+"  "+fmt.Sprintf(f, a...))
	if len(logs) > 600 {
		logs = logs[len(logs)-600:]
	}
}

func setScan(side, s string)      { mu.Lock(); scans[side] = s; mu.Unlock() }
func setNote(s string)            { mu.Lock(); note = s; mu.Unlock() }
func setWait(t time.Time, q bool) { mu.Lock(); waitTo, quota = t, q; mu.Unlock() }
func catOn(k string) bool         { mu.Lock(); defer mu.Unlock(); return !cfg.Off[k] }
func catState(k, s string)        { mu.Lock(); cats[k].State = s; mu.Unlock() }
func rowOn(i int) bool            { mu.Lock(); defer mu.Unlock(); return rows[i].On }
func rowSet(i int, st, detail string) {
	mu.Lock()
	rows[i].Status, rows[i].Detail = st, detail
	rowsVer++
	mu.Unlock()
}
func bump(k string, done, failed int) {
	mu.Lock()
	cats[k].Done += done
	cats[k].Failed += failed
	mu.Unlock()
}
func showNow(e entry) { mu.Lock(); now = Now{now.N + 1, e.Name, e.By, e.Img}; mu.Unlock() }
func setPhase(s string, or ...string) {
	if s == "" && len(or) > 0 {
		s = or[0]
	}
	mu.Lock()
	phase = s
	mu.Unlock()
}

// rebuild recounts everything from the two libraries. Call with mu held or before serving.
func rebuild() {
	src, dst := libs["src"], libs["dst"]
	cats = map[string]*cat{}
	for _, k := range kinds {
		c := &cat{ID: k, On: !cfg.Off[k]}
		if src != nil && k != "playlists" {
			c.Total = len(uriSet(src.lists[k]))
			if dst != nil {
				c.Have = c.Total - len(missing(src.lists[k], dst.lists[k]))
			}
		}
		cats[k] = c
	}
	rows, rowsVer = nil, rowsVer+1
	if src == nil {
		return
	}
	me := acc["src"]
	for _, p := range src.playlists {
		r := plRow{ID: p.ID, Name: p.Name, Img: pick(p.Images), Total: p.total(), On: !cfg.Skip[p.ID]}
		if me != nil && p.Owner.ID != me.ID {
			if r.By = p.Owner.Name; r.By == "" {
				r.By = p.Owner.ID
			}
		}
		rows = append(rows, r)
	}
	countRows()
}

func countRows() {
	n := 0
	for _, r := range rows {
		if r.On {
			n++
		}
	}
	cats["playlists"].Total = n
}

// ---------------------------------------------------------------- signing in

func startLogin(side string) {
	mu.Lock()
	if busy || cfg.ClientID == "" || (side != "src" && side != "dst" && side != "add") {
		mu.Unlock()
		return
	}
	if pending != nil && pending.ln != nil {
		pending.ln.Close()
	}
	scopes := readScopes
	if side != "src" {
		scopes = writeScopes
	}
	l := &login{side: side, verifier: randStr(48), state: randStr(16)}
	l.url = authorizeURL(cfg.ClientID, scopes, l.verifier, l.state)
	pending, barMode, barHint = l, "login-"+side, ""
	issues[side] = ""
	mu.Unlock()

	// Inside the app the answer is caught before it loads; this also covers signing in from a normal browser.
	if ln, err := net.Listen("tcp", "127.0.0.1:8888"); err == nil {
		mu.Lock()
		l.ln = ln
		mu.Unlock()
		go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/callback" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<body style="background:#1ed760;color:#06170c;font:700 40px 'Segoe UI',sans-serif;padding:60px">done, go back to spotify transfer</body>`)
			go callback("http://127.0.0.1:8888" + r.URL.RequestURI())
		}))
	}
	b.ClearCookies() // so the second sign-in doesn't quietly reuse the first account
	b.Layout(true)
	b.Navigate(l.url)
	go watchPage(l)
}

// watchPage turns Spotify's bare error pages into something useful
func watchPage(l *login) {
	for {
		time.Sleep(1500 * time.Millisecond)
		mu.Lock()
		live := pending == l
		mu.Unlock()
		if !live {
			return
		}
		s, err := b.Eval(`(()=>document.body&&location.host==='accounts.spotify.com'?document.body.innerText.slice(0,400):'')()`)
		if err != nil {
			continue
		}
		h := ""
		if s = strings.ToLower(s); strings.Contains(s, "redirect_uri") || strings.Contains(s, "redirect uri") {
			h = "redirect"
		} else if strings.Contains(s, "invalid_client") || strings.Contains(s, "invalid client") {
			h = "client"
		}
		mu.Lock()
		if pending == l {
			barHint = h
		}
		mu.Unlock()
	}
}

func isCallback(u string) bool { return strings.HasPrefix(u, redirectURI+"?") }

func callback(raw string) {
	u, err := url.Parse(raw)
	if err != nil {
		return
	}
	q := u.Query()
	mu.Lock()
	l := pending
	if l == nil || q.Get("state") != l.state {
		mu.Unlock()
		return
	}
	mu.Unlock()
	closeBar()
	if q.Get("code") == "" {
		addLog("Sign-in cancelled.")
		return
	}
	setScan(l.side, "signing in")
	if err := finishLogin(l, q.Get("code")); err != nil {
		setScan(l.side, "")
		msg := err.Error()
		if s := status(err); s == 403 {
			msg = "notadded"
		}
		mu.Lock()
		issues[l.side] = msg
		mu.Unlock()
		addLog("✗ Sign-in didn't work: %v", err)
	}
}

func finishLogin(l *login, code string) error {
	ctx := context.Background()
	mu.Lock()
	id := cfg.ClientID
	mu.Unlock()
	t, err := tokenCall(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI}, "client_id": {id}, "code_verifier": {l.verifier}})
	if err != nil {
		return err
	}
	a := &account{Client: id, Write: l.side != "src"}
	a.take(t)
	var me struct {
		ID     string  `json:"id"`
		Name   string  `json:"display_name"`
		Images []image `json:"images"`
	}
	if err := a.call(ctx, "GET", "/me", nil, nil, &me); err != nil {
		return err
	}
	if me.ID == "" {
		return errors.New("spotify didn't say who this is")
	}
	a.ID, a.Name, a.Image = me.ID, me.Name, pick(me.Images)
	if a.Name == "" {
		a.Name = me.ID
	}
	mu.Lock()
	other := map[string]string{"src": "dst", "dst": "src"}[l.side]
	if o := acc[other]; o != nil && o.ID == a.ID {
		mu.Unlock()
		return fmt.Errorf("that's %s again, this side needs the other account", o.shown())
	}
	if old := findAccount(a.ID); old != nil { // known already: keep its name, refresh its login
		old.mu.Lock()
		if a.Write || !old.Write || old.Dead {
			old.Access, old.Refresh, old.Expires, old.Client, old.Write = a.Access, a.Refresh, a.Expires, a.Client, a.Write
		}
		old.Name, old.Image, old.Dead = a.Name, a.Image, false
		old.mu.Unlock()
		a = old
	} else {
		saved = append(saved, a)
	}
	if l.side != "add" {
		useLocked(l.side, a)
	}
	mu.Unlock()
	saveAccounts()
	addLog("Signed in as %s.", a.shown())
	if l.side == "add" {
		return nil
	}
	return scan(ctx, l.side)
}

// pickAccount moves a saved account to a side, without another login
func pickAccount(side, id string) {
	mu.Lock()
	a, other := findAccount(id), map[string]string{"src": "dst", "dst": "src"}[side]
	if busy || a == nil || other == "" || scans[side] != "" || scans[other] != "" || acc[side] == a {
		mu.Unlock()
		return
	}
	if a.Dead || (side == "dst" && !a.Write) {
		mu.Unlock()
		startLogin(side)
		return
	}
	if acc[other] == a { // it was on the other side: swap if that works, else just move it
		was := acc[side]
		if other == "dst" && was != nil && !was.Write {
			was = nil
		}
		useLocked(other, was)
	}
	useLocked(side, a)
	mu.Unlock()
	go scanSide(side)
	go scanSide(other)
}

func renameAccount(id, label string) {
	if r := []rune(strings.Join(strings.Fields(label), " ")); len(r) > 40 {
		label = string(r[:40])
	} else {
		label = string(r)
	}
	mu.Lock()
	a := findAccount(id)
	if a != nil {
		if label == a.Name {
			label = ""
		}
		a.Label = label
	}
	mu.Unlock()
	saveAccounts()
}

func removeAccount(id string) {
	mu.Lock()
	a := findAccount(id)
	if busy || a == nil || scans["src"] != "" || scans["dst"] != "" {
		mu.Unlock()
		return
	}
	for _, side := range []string{"src", "dst"} {
		if acc[side] == a {
			useLocked(side, nil)
		}
	}
	saved = slices.DeleteFunc(saved, func(x *account) bool { return x == a })
	mu.Unlock()
	saveAccounts()
	addLog("Removed %s and its saved login.", a.shown())
}

func scan(ctx context.Context, side string) error {
	mu.Lock()
	a := acc[side]
	mu.Unlock()
	if a == nil {
		return nil
	}
	l, err := scanLibrary(ctx, a, side)
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	if acc[side] != a {
		return nil
	}
	libs[side] = l
	if !busy {
		rebuild()
	}
	return nil
}

func scanAll() {
	for _, s := range []string{"src", "dst"} {
		go scanSide(s)
	}
}

func scanSide(s string) {
	mu.Lock()
	skip := busy || scans[s] != "" || acc[s] == nil
	who := acc[s]
	if !skip {
		scans[s] = "reading the library"
		issues[s] = ""
	}
	mu.Unlock()
	if skip {
		return
	}
	err := scan(context.Background(), s)
	setScan(s, "")
	if err != nil {
		mu.Lock()
		if errors.Is(err, errSignedOut) {
			who.Dead = true
			if acc[s] == who {
				delete(acc, s)
				delete(libs, s)
				rebuild()
			}
			err = fmt.Errorf("%s was signed out, log in again", who.shown())
		}
		issues[s] = err.Error()
		mu.Unlock()
		addLog("✗ %v", err)
	}
}

func closeBar() {
	mu.Lock()
	if pending != nil && pending.ln != nil {
		ln := pending.ln
		time.AfterFunc(2*time.Second, func() { ln.Close() })
	}
	pending, barMode, barHint = nil, "", ""
	mu.Unlock()
	b.Layout(false)
	b.Navigate("about:blank")
}

var clientRe = regexp.MustCompile(`/dashboard/([0-9a-f]{32})\b`)

// openSetup shows Spotify's developer page inside the app and picks up the client id by itself
func openSetup(users bool) {
	mu.Lock()
	u := dashboard
	barMode, barHint = "setup", ""
	if users && cfg.ClientID != "" {
		u, barMode = dashboard+"/"+cfg.ClientID+"/users", "users"
	}
	mode := barMode
	mu.Unlock()
	b.Layout(true)
	b.Navigate(u)
	for mode == "setup" {
		time.Sleep(700 * time.Millisecond)
		mu.Lock()
		live := barMode == "setup"
		mu.Unlock()
		if !live {
			return
		}
		if s, err := b.Eval(`(()=>location.href)()`); err == nil && strings.HasPrefix(s, "https://developer.spotify.com/") {
			if m := clientRe.FindStringSubmatch(s); m != nil {
				if setClient(m[1]) {
					addLog("Picked up the client id from your app's page.")
				}
				mu.Lock()
				barHint = "got"
				mu.Unlock()
			}
		}
	}
}

func setClient(id string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) {
		return false
	}
	mu.Lock()
	same := cfg.ClientID == id
	if !same && !busy {
		cfg.ClientID = id
		saveConfigLocked() // saved accounts stay, each remembers the key it was logged in with
	}
	mu.Unlock()
	return !same
}

// ---------------------------------------------------------------- start and stop

func startCopy() {
	mu.Lock()
	if busy || acc["src"] == nil || acc["dst"] == nil || libs["src"] == nil || scans["src"] != "" || scans["dst"] != "" {
		mu.Unlock()
		return
	}
	busy, ended, note, runErr, now, started = true, "", "", "", Now{N: now.N}, time.Now()
	phase = "getting ready"
	ctx, stop := context.WithCancel(context.Background())
	cancel = stop
	mu.Unlock()
	b.Awake(true)
	err := runCopy(ctx)
	stop()
	b.Awake(false)

	mu.Lock()
	busy, phase = false, ""
	failed := 0
	for _, c := range cats {
		failed += c.Failed
		if c.State == "now" {
			c.State = ""
		}
	}
	for i := range rows {
		if rows[i].Status == "now" {
			rows[i].Status, rows[i].Detail = "", ""
		}
	}
	rowsVer++
	if libs["dst"] != nil {
		libs["dst"].at = time.Time{} // look again before the next run
	}
	name := acc["dst"].shown()
	switch {
	case err == nil:
		ended = "done"
	case errors.Is(err, context.Canceled):
		ended = "stopped"
	default:
		ended, runErr = "error", err.Error()
		if errors.Is(err, errSignedOut) {
			runErr = "spotify signed one of the accounts out, log in again"
		}
	}
	mu.Unlock()
	switch {
	case err == nil && failed == 0:
		addLog("Finished, %s has everything.", name)
		b.Notify("Copy finished", name+" now has everything you picked.")
	case err == nil:
		addLog("Finished, %d couldn't be added.", failed)
		b.Notify("Copy finished", fmt.Sprintf("%d things couldn't be added, they're in the log.", failed))
	case ended == "stopped":
		addLog("Stopped. Press continue any time, it picks up where it left off.")
	default:
		addLog("✗ Stopped: %v", err)
		b.Notify("The copy stopped", "Open Spotify Transfer to carry on where it left off.")
		if errors.Is(err, errSignedOut) { // find out which one, so the list can say so
			go scanSide("src")
			go scanSide("dst")
		}
	}
}

func runCopy(ctx context.Context) error {
	for _, s := range []string{"src", "dst"} {
		mu.Lock()
		l := libs[s]
		mu.Unlock()
		if l == nil || time.Since(l.at) > 15*time.Minute {
			err := scan(ctx, s)
			setScan(s, "")
			if err != nil {
				return err
			}
		}
	}
	mu.Lock()
	rebuild()
	r := &runner{ctx: ctx, src: acc["src"], dst: acc["dst"], from: libs["src"], to: libs["dst"], exact: !cfg.Quick}
	mu.Unlock()
	r.job = openJob(r.src.ID, r.dst.ID)
	return r.run()
}

// progress is weighed by how long each thing takes, so the level climbs evenly
func progress() (pct float64, left int) {
	total, done := 0.0, 0.0
	st := float64(step()) / float64(time.Second)
	for _, k := range kinds {
		c := cats[k]
		if !c.On {
			continue
		}
		w := st + .25
		switch {
		case k == "playlists":
			continue
		case cfg.Quick || k == "artists":
			w = (st + .3) / 40
		}
		total += float64(c.Total) * w
		done += min(float64(c.Have+c.Done+c.Failed), float64(c.Total)) * w
	}
	if cats["playlists"].On {
		for _, r := range rows {
			if !r.On {
				continue
			}
			w := 2 + float64(r.Total)/100*1.2
			if r.By != "" {
				w = st + .3
			}
			total += w
			if r.Status != "" && r.Status != "now" {
				done += w
			}
		}
	}
	if total == 0 {
		return 0, 0
	}
	return done / total * 100, int(total - done)
}

// ---------------------------------------------------------------- local API

type side struct {
	Name  string `json:"name"`
	Image string `json:"image"`
	Ready bool   `json:"ready"`
	Scan  string `json:"scan"`
	Issue string `json:"issue"`
}

func stateJSON(have string) []byte {
	mu.Lock()
	defer mu.Unlock()
	view := func(s string) side {
		v := side{Scan: scans[s], Issue: issues[s], Ready: libs[s] != nil}
		if a := acc[s]; a != nil {
			v.Name, v.Image = a.shown(), a.Image
		}
		return v
	}
	cs := []*cat{}
	for _, k := range []string{"liked", "playlists", "albums", "artists", "shows", "episodes", "audiobooks"} {
		cs = append(cs, cats[k])
	}
	pct, left := progress()
	list := []map[string]any{}
	for _, a := range saved {
		on := ""
		for _, k := range []string{"src", "dst"} {
			if acc[k] == a {
				on = k
			}
		}
		list = append(list, map[string]any{"id": a.ID, "label": a.shown(), "name": a.Name, "image": a.Image, "write": a.Write, "dead": a.Dead, "on": on})
	}
	st := map[string]any{
		"clientId": cfg.ClientID, "redirect": redirectURI, "quick": cfg.Quick, "src": view("src"), "dst": view("dst"), "accounts": list,
		"cats": cs, "rowsVer": rowsVer, "now": now, "phase": phase, "note": note, "error": runErr, "ended": ended, "busy": busy,
		"pct": pct, "left": left, "logs": logs, "bar": barMode, "hint": barHint, "wait": 0, "quota": quota, "version": buildID, "update": updated,
	}
	if !waitTo.IsZero() {
		st["wait"] = waitTo.Unix()
	}
	if fmt.Sprint(rowsVer) != have {
		st["rows"] = rows
	}
	raw, _ := json.Marshal(st)
	return raw
}

func serve(ln net.Listener) {
	mux := http.NewServeMux()
	ui, _ := fs.Sub(uiFS, "ui")
	files := http.FileServer(http.FS(ui))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		files.ServeHTTP(w, r)
	})
	api := func(path string, f func(http.ResponseWriter, *http.Request)) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Transfer") != "1" { // a web page can't send this to us
				http.Error(w, "forbidden", 403)
				return
			}
			f(w, r)
		})
	}
	do := func(path string, f func(arg string)) {
		api(path, func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				V string `json:"v"`
			}
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in)
			f(in.V)
			_, _ = w.Write([]byte("{}"))
		})
	}
	api("/api/version", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(buildID)) })
	api("/api/copying", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if busy {
			_, _ = w.Write([]byte("yes"))
		}
	})
	api("/api/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(stateJSON(r.URL.Query().Get("rows")))
	})
	do("/api/client", func(v string) { setClient(v) })
	do("/api/forget", func(string) {
		mu.Lock()
		if !busy {
			cfg.ClientID = ""
			saveConfigLocked()
		}
		mu.Unlock()
	})
	do("/api/setup", func(string) { go openSetup(false) })
	do("/api/users", func(string) { go openSetup(true) })
	do("/api/login", func(v string) { go startLogin(v) })
	do("/api/use", func(v string) { // "src <id>" or "dst <id>"
		side, id, _ := strings.Cut(v, " ")
		pickAccount(side, id)
	})
	do("/api/rename", func(v string) { // "<id> <new name>"
		id, label, _ := strings.Cut(v, " ")
		renameAccount(id, label)
	})
	do("/api/remove", removeAccount)
	do("/api/back", func(string) { go closeBar() })
	do("/api/outside", func(string) { // finish the sign-in in their normal browser
		mu.Lock()
		l := pending
		mu.Unlock()
		if l != nil && l.ln != nil {
			openExternal(l.url)
		}
	})
	do("/api/rescan", func(string) { scanAll() })
	do("/api/kind", func(v string) {
		mu.Lock()
		if c := cats[v]; c != nil && !busy {
			cfg.Off[v] = !cfg.Off[v]
			c.On = !cfg.Off[v]
			saveConfigLocked()
		}
		mu.Unlock()
	})
	do("/api/pick", func(v string) { // a playlist id, "all" or "none"
		mu.Lock()
		if !busy {
			for i := range rows {
				if v == "all" || v == "none" {
					rows[i].On = v == "all"
				} else if rows[i].ID == v {
					rows[i].On = !rows[i].On
				}
				if rows[i].On {
					delete(cfg.Skip, rows[i].ID)
				} else {
					cfg.Skip[rows[i].ID] = true
				}
			}
			rowsVer++
			countRows()
			saveConfigLocked()
		}
		mu.Unlock()
	})
	do("/api/quick", func(v string) {
		mu.Lock()
		if !busy {
			cfg.Quick = v == "1"
			saveConfigLocked()
		}
		mu.Unlock()
	})
	do("/api/start", func(string) { go startCopy() })
	do("/api/stop", func(string) {
		mu.Lock()
		if cancel != nil {
			cancel()
		}
		mu.Unlock()
	})
	do("/api/restart", func(string) { restart() })
	do("/api/show", func(string) { b.Show() })
	do("/api/quit", func(string) { go func() { time.Sleep(200 * time.Millisecond); b.Quit() }() })

	host := ln.Addr().String()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host { // only ever answer to our own address
			http.Error(w, "forbidden", 403)
			return
		}
		mux.ServeHTTP(w, r)
	})}
	_ = srv.Serve(ln)
}

// listen claims the app's port; if the app is already open it is brought forward instead (nil, nil)
func listen() (net.Listener, error) {
	addr := "127.0.0.1:" + appPortS
	ln, err := net.Listen("tcp", addr)
	if err == nil {
		return ln, nil
	}
	call := func(path string) (string, bool) {
		req, _ := http.NewRequest("POST", "http://"+addr+path, nil)
		req.Header.Set("X-Transfer", "1")
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
		if err != nil {
			return "", false
		}
		defer resp.Body.Close()
		buf := make([]byte, 32)
		n, _ := resp.Body.Read(buf)
		return string(buf[:n]), resp.StatusCode == 200
	}
	if v, ok := call("/api/version"); ok && v == buildID {
		call("/api/show")
		return nil, nil
	}
	if s, ok := call("/api/copying"); ok && s == "yes" { // a freshly updated exe opened mid-copy: let the copy finish
		call("/api/show")
		return nil, nil
	}
	call("/api/quit")
	for i := 0; i < 40; i++ {
		time.Sleep(250 * time.Millisecond)
		if ln, err = net.Listen("tcp", addr); err == nil {
			time.Sleep(1500 * time.Millisecond)
			return ln, nil
		}
	}
	return nil, errors.New("An older copy of " + appName + " is still running. Quit it and try again.")
}
