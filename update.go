// Self-update: looks for a newer release, checks it, and puts it in place of this exe.
// It never interrupts anything: the new version runs the next time the app opens, or when "restart" is pressed.
package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	releasesURL = "https://api.github.com/repos/crownedtools/downloads/releases?per_page=30"
	assetPrefix = "https://github.com/crownedtools/downloads/releases/download/" // nothing is ever downloaded from anywhere else
	exeMagic    = "MZ"
	selfExe, _  = os.Executable() // asked once at the start: after a swap the answer could be the old file
	updated     string            // the version waiting for a restart (guarded by mu)
)

var tagRe = regexp.MustCompile(`^spotify-transfer-(\d+)\.(\d+)\.(\d+)$`)

func versionOf(tag string) (v [3]int, ok bool) {
	m := tagRe.FindStringSubmatch(tag)
	if m == nil {
		return v, false
	}
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v, true
}

func newer(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func fetch(u string, limit int64) ([]byte, error) {
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && int64(len(raw)) > limit {
		err = errors.New("too big")
	}
	return raw, err
}

// tryUpdate returns the version it installed, or "" when there is nothing newer than have
func tryUpdate(have string) (string, error) {
	raw, err := fetch(releasesURL, 4<<20)
	if err != nil {
		return "", err
	}
	var rels []struct {
		Tag    string `json:"tag_name"`
		Draft  bool   `json:"draft"`
		Pre    bool   `json:"prerelease"`
		Assets []struct {
			Name   string `json:"name"`
			URL    string `json:"browser_download_url"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(raw, &rels); err != nil {
		return "", err
	}
	best, _ := versionOf("spotify-transfer-" + have)
	tag, link, digest := "", "", ""
	for _, r := range rels {
		v, ok := versionOf(r.Tag)
		if !ok || r.Draft || r.Pre || !newer(v, best) {
			continue
		}
		for _, a := range r.Assets {
			if a.Name == r.Tag+".zip" && strings.HasPrefix(a.URL, assetPrefix) && strings.HasPrefix(a.Digest, "sha256:") {
				best, tag, link, digest = v, r.Tag, a.URL, strings.TrimPrefix(a.Digest, "sha256:")
			}
		}
	}
	if tag == "" {
		return "", nil
	}
	pack, err := fetch(link, 80<<20)
	if err != nil {
		return "", err
	}
	if h := sha256.Sum256(pack); hex.EncodeToString(h[:]) != digest {
		return "", errors.New("the download was damaged")
	}
	zr, err := zip.NewReader(bytes.NewReader(pack), int64(len(pack)))
	if err != nil {
		return "", err
	}
	for _, f := range zr.File {
		if f.Name != "Spotify Transfer.exe" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		exe, err := io.ReadAll(io.LimitReader(rc, 200<<20))
		rc.Close()
		if err != nil || !bytes.HasPrefix(exe, []byte(exeMagic)) {
			return "", errors.New("the download isn't an app")
		}
		return strings.TrimPrefix(tag, "spotify-transfer-"), swapExe(exe)
	}
	return "", errors.New("the download has no app in it")
}

func oldExe(self string) string { return self + ".old" }

// swapExe: Windows won't overwrite a running exe but does let it be renamed
func swapExe(exe []byte) error {
	self := selfExe
	next := self + ".new"
	if err := os.WriteFile(next, exe, 0755); err != nil {
		return err
	}
	_ = os.Remove(oldExe(self))
	if err := os.Rename(self, oldExe(self)); err != nil {
		_ = os.Remove(next)
		return err
	}
	if err := os.Rename(next, self); err != nil {
		_ = os.Rename(oldExe(self), self) // put it back
		_ = os.Remove(next)
		return err
	}
	return nil
}

func updater() {
	if self := selfExe; self != "" { // left over from the last update
		for i := 0; i < 5 && os.Remove(oldExe(self)) != nil; i++ {
			if _, err := os.Stat(oldExe(self)); err != nil {
				break
			}
			time.Sleep(2 * time.Second)
		}
	}
	have, told := buildID, false
	for {
		v, err := tryUpdate(have)
		switch {
		case err != nil && !told:
			told = true // offline or a read-only folder: say it once, keep trying quietly
			addLog("Couldn't check for updates (%v).", err)
		case v != "":
			have = v
			mu.Lock()
			updated = v
			mu.Unlock()
			addLog("Updated to %s, it's used the next time the app opens.", v)
		}
		time.Sleep(6 * time.Hour)
	}
}

// restart opens the new exe, which takes over from this one (see listen)
func restart() {
	mu.Lock()
	ok := updated != "" && !busy
	mu.Unlock()
	if !ok || selfExe == "" {
		return
	}
	c := exec.Command(selfExe)
	c.Dir = filepath.Dir(selfExe)
	_ = c.Start()
}
