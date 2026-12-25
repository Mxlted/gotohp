package core

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBearerTokenIsReplacedBeforeItExpires(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lifetime time.Duration
		offline  bool
		want     string
		requests int
	}{
		{name: "valid for an hour", lifetime: time.Hour, want: "current"},
		{name: "about to expire", lifetime: time.Minute, want: "new", requests: 1},
		{name: "about to expire while offline", lifetime: time.Minute, offline: true, want: "current", requests: 1},
		{name: "expired", lifetime: -time.Minute, want: "new", requests: 1},
		{name: "expired while offline", lifetime: -time.Minute, offline: true, requests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			api := duplicateTestAPI(func(req *http.Request) (*http.Response, error) {
				requests++
				if tc.offline {
					return nil, errors.New("network is unreachable")
				}
				body := "Auth=new\nExpiry=" + strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			api.authResponseCache = map[string]string{"Auth": "current", "Expiry": strconv.FormatInt(time.Now().Add(tc.lifetime).Unix(), 10)}
			token, err := api.BearerToken()
			if token != tc.want || (err != nil) != (tc.want == "") || requests != tc.requests {
				t.Fatalf("token = %q, %v after %d requests; want %q after %d", token, err, requests, tc.want, tc.requests)
			}
			if token == "new" {
				if again, err := api.BearerToken(); again != "new" || err != nil || requests != 1 {
					t.Fatalf("second token = %q, %v after %d requests", again, err, requests)
				}
			}
		})
	}
}
