package files

import (
	"encoding/base64"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func TestParseFilePage(t *testing.T) {
	forward := encodeFilePage(filePageCursor{FileID: "file_forward", ScopeID: "scope_a"})
	backward := encodeFilePage(filePageCursor{FileID: "file_backward", ScopeID: "scope_a", Before: true})
	for _, query := range []string{
		"page=invalid!", "page=page_!", "page=page_" + base64.RawURLEncoding.EncodeToString([]byte("null")),
		"page=page_" + base64.RawURLEncoding.EncodeToString([]byte(`{"file_id":false}`)),
		"page=" + forward, "page=" + forward + "&scope_id=scope_b",
		"page=" + forward + "&scope_id=scope_a&after_id=file_other",
		"page=" + forward + "&scope_id=scope_a&before_id=file_other",
	} {
		t.Run("reject "+query, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/?"+query, nil)
			if _, _, err := parseFilePage(r); err == nil {
				t.Fatal("accepted invalid or conflicting page cursor")
			}
		})
	}
	for _, tc := range []struct {
		query  string
		after  string
		before string
	}{
		{},
		{query: "after_id=file_a", after: "file_a"},
		{query: "before_id=file_b", before: "file_b"},
		{query: "after_id=file_a&before_id=file_b", after: "file_a", before: "file_b"},
		{query: "page=" + url.QueryEscape(forward) + "&scope_id=scope_a", after: "file_forward"},
		{query: "page=" + url.QueryEscape(backward) + "&scope_id=scope_a", before: "file_backward"},
	} {
		t.Run("accept "+tc.query, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/?"+tc.query, nil)
			after, before, err := parseFilePage(r)
			if err != nil || after != tc.after || before != tc.before {
				t.Fatalf("got (%q, %q, %v), want (%q, %q, nil)", after, before, err, tc.after, tc.before)
			}
		})
	}
}

func TestParseFileIDsFilter(t *testing.T) {
	if ids, ok, err := parseFileIDsFilter(httptest.NewRequest("GET", "/?limit=5", nil)); err != nil || ok || len(ids) != 0 {
		t.Fatalf("absent ids = (%v, %t, %v), want (nil, false, nil)", ids, ok, err)
	}
	ids, ok, err := parseFileIDsFilter(httptest.NewRequest("GET", "/?ids[]=file_a&ids[]=file_b&ids[]=file_a&ids=%20file_c%20", nil))
	if err != nil || !ok || !slices.Equal(ids, []string{"file_a", "file_b", "file_c"}) {
		t.Fatalf("deduplicated ids = (%v, %t, %v)", ids, ok, err)
	}
	tooMany := make([]string, 0, maxFileIDsFilter+1)
	for i := range maxFileIDsFilter + 1 {
		tooMany = append(tooMany, fmt.Sprintf("ids[]=file_%d", i))
	}
	for _, query := range []string{
		"ids[]=",
		"ids[]=%20%20",
		"ids[]=file_a&limit=10",
		"ids[]=file_a&page=page_abc",
		"ids[]=file_a&after_id=file_b",
		"ids[]=file_a&before_id=file_b",
		strings.Join(tooMany, "&"),
	} {
		t.Run("reject "+query[:min(len(query), 32)], func(t *testing.T) {
			if _, _, err := parseFileIDsFilter(httptest.NewRequest("GET", "/?"+query, nil)); err == nil {
				t.Fatal("expected invalid_request_error")
			}
		})
	}
}
