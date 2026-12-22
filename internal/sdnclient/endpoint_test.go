package sdnclient

import (
	"strings"
	"testing"
)

func TestEndpointMembership(t *testing.T) {
	for _, tc := range []struct {
		body       string
		found, bad bool
	}{
		{"Id: net\nEndpoints: \n -of:abc/10\nTunnel Ids: \nMirror Port: of:abc/1", false, false},
		{"Id: net\nEndpoints: \n -of:abc/1\nTunnel Ids:", true, false},
		{"Id: net\nEndpoints: \nTunnel Ids:", false, false},
		{"Id: net\nEndpoints: \n -of:abc/1", false, true},
		{"<html>", false, true},
	} {
		found, err := parseEndpoint(strings.NewReader(tc.body), "net", "of:abc/1")
		if found != tc.found || (err != nil) != tc.bad {
			t.Fatalf("%q: %t %v", tc.body, found, err)
		}
	}
}
