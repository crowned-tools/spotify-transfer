//go:build !windows

// Headless stand-in used for testing the engine and interface.
package main

import (
	"fmt"
	"net/http"
	"strings"
)

type headless struct{ done chan struct{} }

func (h *headless) Navigate(u string) {
	if strings.HasPrefix(u, "http") {
		go func() {
			if r, err := http.Get(u); err == nil {
				r.Body.Close()
			}
		}()
	}
}
func (h *headless) Eval(string) (string, error) { return "", nil }
func (h *headless) Layout(bool)                 {}
func (h *headless) ClearCookies()               {}
func (h *headless) Awake(bool)                  {}
func (h *headless) Show()                       {}
func (h *headless) Notify(t, s string)          { fmt.Println("notify:", t, "|", s) }
func (h *headless) Quit()                       { close(h.done) }

func openExternal(string)             {}
func seal(b []byte) ([]byte, error)   { return b, nil }
func unseal(b []byte) ([]byte, error) { return b, nil }

func main() {
	h := &headless{make(chan struct{})}
	b = h
	ln, err := listen()
	if err != nil || ln == nil {
		fmt.Println(err)
		return
	}
	setupData()
	loadConfig()
	go serve(ln)
	scanAll()
	go updater()
	<-h.done
}
