package secrets

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func TestMasker_Mask(t *testing.T) {
	const odd = `p/a ss&"+é`
	tests := []struct {
		name    string
		secrets []string
		in      string
		want    string
	}{
		{"plain", []string{"hunter22"}, "a hunter22 b hunter22", "a *** b ***"},
		{"query escaped", []string{odd}, "k=" + url.QueryEscape(odd), "k=***"},
		{"path escaped", []string{odd}, "/" + url.PathEscape(odd) + "/x", "/***/x"},
		{"path as printed by Go", []string{odd}, (&url.URL{Path: "/v/" + odd}).String(), "/v/***"},
		{"quoted", []string{odd}, fmt.Sprintf("%q", odd), `"***"`},
		{"longer first", []string{"abcd", "abcd-efgh"}, "abcd-efgh abcd", "*** ***"},
		{"longer first, added in reverse", []string{"abcd-efgh", "abcd"}, "abcd-efgh abcd", "*** ***"},
		{"too short", []string{"", "a", "abc", "a b", "ééé"}, "abc a b a%20b ééé", "abc a b a%20b ééé"},
		{"shortest masked", []string{"éééé"}, "éééé", "***"},
		{"no secrets", nil, "text", "text"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Masker{}
			for _, s := range tt.secrets {
				m.Add(s)
			}
			if got := m.Mask(tt.in); got != tt.want {
				t.Errorf("Mask(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestMasker_MaskError(t *testing.T) {
	m := &Masker{}
	m.Add("hunter22")

	if m.MaskError(nil) != nil {
		t.Error("expected nil to stay nil")
	}
	plain := errors.New("boom")
	if got := m.MaskError(plain); got != plain {
		t.Errorf("expected an error without secrets to be returned as it is, got %v", got)
	}

	err := m.MaskError(fmt.Errorf("task failed: %w", &url.Error{Op: "Get", URL: "http://x/?k=hunter22", Err: context.Canceled}))
	if want := `task failed: Get "http://x/?k=***": context canceled`; err.Error() != want {
		t.Errorf("got %q, want %q", err, want)
	}
	if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Error("errors.Is must match what the original error matches")
	}
	if !errors.Is(m.MaskError(fmt.Errorf("hunter22: %w", err)), context.Canceled) {
		t.Error("errors.Is must work through an error masked twice")
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		t.Errorf("the original error is reachable and holds the secret: %v", urlErr)
	}
}

func TestMasker_Nil(t *testing.T) {
	m := MaskerFromContext(context.Background())
	m.Add("hunter22")
	if got := m.Mask("hunter22"); got != "hunter22" {
		t.Errorf("expected text to stay as it is without a masker, got %q", got)
	}
}

func TestMasker_ConcurrentUse(t *testing.T) {
	m := &Masker{}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			secret := fmt.Sprintf("secret-%d-value", i)
			m.Add(secret)
			if got := m.Mask("x " + secret); strings.Contains(got, secret) {
				t.Errorf("not masked: %q", got)
			}
		}()
	}
	wg.Wait()
}
