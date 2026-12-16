package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHistoryPagination(t *testing.T) {
	for _, repeat := range []bool{true, false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("page") {
			case "":
				fmt.Fprint(w, `{"data":[{"id":"a"}],"next_page":"x+=&"}`)
			case "x+=&":
				if repeat {
					fmt.Fprint(w, `{"data":[],"next_page":"x+=&"}`)
					return
				}
				fmt.Fprint(w, `{"data":[],"next_page":"last"}`)
			case "last":
				fmt.Fprint(w, `{"data":[{"id":"b"}],"next_page":null}`)
			default:
				w.WriteHeader(400)
			}
		}))
		a := api{client: srv.Client(), base: srv.URL}
		got, err := a.eventHistory(t.Context(), "/v1/sessions/test")
		srv.Close()
		if repeat {
			if err == nil || err.Error() != "repeated history cursor" {
				t.Fatal(err)
			}
		} else if err != nil || len(got) != 2 || got[0].ID != "a" || got[1].ID != "b" {
			t.Fatal(got, err)
		}
	}
}
