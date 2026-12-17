package protocol

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
)

// NowISO returns the current time formatted like serve.py (ISO-8601 seconds).
func NowISO() string {
	return time.Now().Format(time.RFC3339)
}

// NewID returns a random UUID v4 string.
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// NewHexID returns 32 random hex characters (uuid4().hex equivalent).
func NewHexID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// Fingerprint computes the asset change fingerprint from size and mtime.
func Fingerprint(size int64, mtime float64) string {
	return fmt.Sprintf("%d:%d", size, int64(math.Round(mtime*1e6)))
}

// NormalizeRelPath converts a relative path to forward-slash form with no
// leading "./" or "/".
func NormalizeRelPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimLeft(p, "/")
	return p
}

// FolderOf returns the forward-slash parent folder of a normalized rel path.
func FolderOf(relPath string) string {
	rel := NormalizeRelPath(relPath)
	i := strings.LastIndex(rel, "/")
	if i <= 0 {
		return ""
	}
	return rel[:i]
}

// BuildPairingURI builds a canonical decisionhub://pair URI for QR and clipboard pairing.
func BuildPairingURI(hubURL, token string) string {
	u := strings.TrimRight(strings.TrimSpace(hubURL), "/")
	q := url.Values{}
	q.Set("url", u)
	if tok := strings.TrimSpace(token); tok != "" {
		q.Set("token", tok)
	}
	return "decisionhub://pair?" + q.Encode()
}
