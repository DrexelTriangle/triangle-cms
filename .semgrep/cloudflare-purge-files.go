package example

import "encoding/json"

type badPayload struct {
	// ruleid: triangle-cloudflare-purge-by-url
	Files []string `json:"files"`
}

type goodPayload struct {
	// ok: triangle-cloudflare-purge-by-url
	Prefixes []string `json:"prefixes,omitempty"`
}

func bad(urls []string) {
	// ruleid: triangle-cloudflare-purge-by-url
	json.Marshal(map[string][]string{"files": urls})

	body := map[string]any{}
	// ruleid: triangle-cloudflare-purge-by-url
	body["files"] = urls
	json.Marshal(body)
}

func good(prefixes []string) {
	// ok: triangle-cloudflare-purge-by-url
	json.Marshal(map[string][]string{"prefixes": prefixes})

	// ok: triangle-cloudflare-purge-by-url
	json.Marshal(map[string][]string{"tags": {"homepage"}})
}
