package webtools

import "net/http"

type Client struct {
	search                SearchProvider
	fetchHTTP             http.RoundTripper
	disableSSRFProtection bool
}

func NewClient(search SearchProvider, fetchTransport http.RoundTripper) *Client {
	return &Client{search: search, fetchHTTP: fetchTransport}
}

func (c *Client) WithDisableSSRFProtection(disable bool) *Client {
	if c != nil {
		c.disableSSRFProtection = disable
	}
	return c
}
