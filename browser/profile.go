package browser

import (
	"github.com/agentable/go-requests"
)

type profile struct {
	name    string
	headers requests.HeaderOrder
}

// Chrome145 returns a fixed Chrome 145 identity profile.
func Chrome145() requests.Profile {
	return profile{
		name:    "Chrome145",
		headers: chromeHeaders(),
	}
}

// Firefox148 returns a fixed Firefox 148 identity profile.
func Firefox148() requests.Profile {
	return profile{
		name:    "Firefox148",
		headers: firefoxHeaders(),
	}
}

func (p profile) Name() string {
	return p.name
}

func (p profile) Options() []requests.Option {
	return []requests.Option{requests.WithOrderedHeaders(p.headers), requests.WithHTTP2()}
}

func chromeHeaders() requests.HeaderOrder {
	return append(baseHeaders("en-US,en;q=0.9"),
		requests.HeaderField{Key: "Sec-CH-UA", Values: []string{`"Not:A-Brand";v="99", "Google Chrome";v="145", "Chromium";v="145"`}},
		requests.HeaderField{Key: "Sec-CH-UA-Mobile", Values: []string{"?0"}},
		requests.HeaderField{Key: "Sec-CH-UA-Platform", Values: []string{`"Windows"`}},
		requests.HeaderField{Key: "User-Agent", Values: []string{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36"}},
	)
}

func firefoxHeaders() requests.HeaderOrder {
	return append(baseHeaders("en-US,en;q=0.5"),
		requests.HeaderField{Key: "User-Agent", Values: []string{"Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:148.0) Gecko/20100101 Firefox/148.0"}},
	)
}

func baseHeaders(acceptLanguage string) requests.HeaderOrder {
	return requests.HeaderOrder{
		{Key: ":authority"},
		{Key: ":method"},
		{Key: ":path"},
		{Key: ":scheme"},
		{Key: "Accept-Encoding", Values: []string{"gzip, deflate"}},
		{Key: "Accept-Language", Values: []string{acceptLanguage}},
	}
}
