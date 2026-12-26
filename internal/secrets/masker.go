package secrets

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	mask = "***"

	// minMaskedLength is the shortest value that is masked, in characters.
	// Replacing shorter ones would garble unrelated text.
	minMaskedLength = 4
)

// Masker replaces secret values in text that is recorded or reported. It is safe
// for concurrent use, and a nil Masker leaves everything as it is.
type Masker struct {
	mu    sync.RWMutex
	forms []string // longest first, so a secret inside another cannot break it up
}

// Add makes the masker replace value from now on, both as it is and in the forms
// it takes inside a URL or a quoted string.
func (m *Masker) Add(value string) {
	if m == nil || utf8.RuneCountInString(value) < minMaskedLength {
		return
	}
	quoted := strconv.Quote(value)
	forms := []string{
		value,
		url.QueryEscape(value),
		url.PathEscape(value),
		// Go prints a URL path with fewer escapes than PathEscape, and request
		// errors quote the URL.
		(&url.URL{Path: value}).EscapedPath(),
		quoted[1 : len(quoted)-1],
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, form := range forms {
		if !slices.Contains(m.forms, form) {
			m.forms = append(m.forms, form)
		}
	}
	slices.SortStableFunc(m.forms, func(a, b string) int { return len(b) - len(a) })
}

// Mask returns s with every known secret value replaced.
func (m *Masker) Mask(s string) string {
	if m == nil {
		return s
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, form := range m.forms {
		s = strings.ReplaceAll(s, form, mask)
	}
	return s
}

// MaskValues returns a copy of values with the secrets in them replaced.
func (m *Masker) MaskValues(values map[string]string) map[string]string {
	masked := make(map[string]string, len(values))
	for k, v := range values {
		masked[k] = m.Mask(v)
	}
	return masked
}

// MaskError returns err with the secrets in its message replaced. errors.Is
// still matches what err matches. An error without secrets is returned as it is.
func (m *Masker) MaskError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	masked := m.Mask(msg)
	if masked == msg {
		return err
	}
	return &maskedError{msg: masked, err: err}
}

// maskedError has no Unwrap, because the wrapped errors still hold the secret:
// a *url.Error, for one, carries the full URL.
type maskedError struct {
	msg string
	err error
}

func (e *maskedError) Error() string { return e.msg }

func (e *maskedError) Is(target error) bool { return errors.Is(e.err, target) }

type maskerKey struct{}

// WithMasker returns a context that carries m to providers and child workflows.
func WithMasker(ctx context.Context, m *Masker) context.Context {
	return context.WithValue(ctx, maskerKey{}, m)
}

// MaskerFromContext returns the masker of the current run, or nil outside a run.
func MaskerFromContext(ctx context.Context) *Masker {
	m, _ := ctx.Value(maskerKey{}).(*Masker)
	return m
}
