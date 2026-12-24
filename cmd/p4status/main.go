// Command p4status prints a workspace's state in a few characters, for a shell
// prompt.
//
// A prompt is drawn before every command, so this must never hold the shell up:
// it only reads the daemon's cached answer, and gives up at a deadline. And
// because a prompt is glanced at rather than checked, it says "ok" only when the
// daemon vouches for it.
//
// The output is ASCII because Windows PowerShell decodes a program's output with
// the console's legacy code page, which would mangle anything else.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"time"
)

// summary is the part of the daemon's /summary body that decides what to print.
// A missing "known" decodes as false, so a foreign reply reads as unknown.
type summary struct {
	Known bool `json:"known"`
	Stale bool `json:"stale"`
	Count int  `json:"count"`
}

func main() {
	url := flag.String("url", "http://127.0.0.1:7778/summary", "daemon summary endpoint")
	timeout := flag.Duration("timeout", 100*time.Millisecond, "give up and print p4:? after this long")
	flag.Parse()

	fmt.Println(render(fetch(*url, *timeout)))
}

// fetch returns the zero summary, which is unknown, when anything goes wrong.
func fetch(url string, timeout time.Duration) summary {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return summary{}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return summary{}
	}
	defer resp.Body.Close()
	var s summary
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&s) != nil {
		return summary{}
	}
	return s
}

func render(s summary) string {
	switch {
	case !s.Known, s.Stale && s.Count == 0:
		return "p4:?" // a stale "clean" is not worth more than no answer
	case s.Stale:
		return fmt.Sprintf("p4:*%d?", s.Count)
	case s.Count == 0:
		return "p4:ok"
	default:
		return fmt.Sprintf("p4:*%d", s.Count)
	}
}
