package example

import (
	"net/http"
	"time"
)

func bad(req *http.Request) {
	// ruleid: triangle-http-client-without-timeout
	http.Get("https://api.cloudflare.com/")

	// ruleid: triangle-http-client-without-timeout
	http.DefaultClient.Do(req)

	// ruleid: triangle-http-client-without-timeout
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	c.Do(req)
}

func good(req *http.Request) {
	// ok: triangle-http-client-without-timeout
	c := &http.Client{Timeout: 10 * time.Second}
	c.Do(req)

	// ok: triangle-http-client-without-timeout
	d := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{},
	}
	d.Do(req)
}
