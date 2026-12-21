package hmacsign

import (
	"strings"
	"testing"
	"time"
)

func TestRotationPreservesSingleHeaderAndAuthenticatesBothGenerations(t *testing.T) {
	current, prior, body := []byte("current"), []byte("previous"), []byte(`{"exact": true}`)
	now := time.Unix(1763000000, 0)
	if HeaderWithPrevious(current, nil, now.Unix(), body) != Header(current, now.Unix(), body) {
		t.Fatal("single generation wire format changed")
	}
	header := HeaderWithPrevious(current, prior, now.Unix(), body)
	if strings.Count(header, "v1=") != 2 {
		t.Fatal("wrong candidate count")
	}
	for _, key := range [][]byte{current, prior} {
		if err := Verify(key, header, body, now, 0); err != nil {
			t.Fatal("generation was not authenticated", err)
		}
	}
	if err := VerifyWithPrevious(current, prior, Header(prior, now.Unix(), body), body, now, 0); err != nil {
		t.Fatal("old producer failed during grace")
	}
	if err := VerifyWithPrevious(current, prior, header, []byte(`{"exact":false}`), now, 0); err == nil {
		t.Fatal("tamper passed during rotation")
	}
}
