package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strings"
)

type CanonicalURL struct {
	normalized string
}

func NewCanonicalURL(raw string) (CanonicalURL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return CanonicalURL{}, ErrInvalidURL
	}

	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	q := u.Query()
	for k := range q {
		lower := strings.ToLower(k)
		if strings.HasPrefix(lower, "utm_") || lower == "fbclid" || lower == "ref" {
			q.Del(k)
		}
	}

	u.RawQuery = q.Encode()

	return CanonicalURL{normalized: u.String()}, nil
}

func (c CanonicalURL) String() string {
	return c.normalized
}

func (c CanonicalURL) Hash() string {
	sum := sha256.Sum256([]byte(c.normalized))
	return hex.EncodeToString(sum[:])
}
