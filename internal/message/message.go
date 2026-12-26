// Package message extracts what the mover needs from raw message headers.
//
// Parsing is lenient on purpose: a malformed header must not cause a message
// to be missed.
package message

import (
	"bytes"
	"crypto/sha256"
	"io"
	"mime"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Hash identifies one delivery of a message, independent of its mailbox.
type Hash [sha256.Size]byte

// Info is the parsed form of a raw header block.
type Info struct {
	Hash        Hash
	FromDomains []string // lowercase, without duplicates
	Received    time.Time
	Date        time.Time
	AuthResults []AuthResult // topmost first
}

// Parse reads a raw header block.
func Parse(raw []byte) Info {
	info := Info{Hash: sha256.Sum256(bytes.TrimRight(raw, "\r\n"))}
	var sawReceived, sawDate bool
	for _, f := range fields(raw) {
		switch f.name {
		case "from":
			for _, d := range addressDomains(f.value) {
				if !slices.Contains(info.FromDomains, d) {
					info.FromDomains = append(info.FromDomains, d)
				}
			}
		case "received":
			// Only the topmost one was added by the final receiving server.
			if !sawReceived {
				sawReceived = true
				if i := strings.LastIndexByte(f.value, ';'); i >= 0 {
					info.Received = parseDate(f.value[i+1:])
				}
			}
		case "authentication-results":
			info.addAuthResult(f.value, false)
		case "arc-authentication-results":
			info.addAuthResult(f.value, true)
		case "date":
			if !sawDate {
				sawDate = true
				info.Date = parseDate(f.value)
			}
		}
	}
	return info
}

// Time returns the most trustworthy message time and where it came from. The
// time is zero if none is known.
func (i Info) Time(internalDate time.Time) (time.Time, string) {
	switch {
	case !i.Received.IsZero():
		return i.Received, "received"
	case !internalDate.IsZero():
		return internalDate, "internaldate"
	case !i.Date.IsZero():
		return i.Date, "date"
	}
	return time.Time{}, "unknown"
}

type field struct{ name, value string }

// fields splits a header block, joining folded lines and ignoring broken ones.
func fields(raw []byte) []field {
	var out []field
	folding := false
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if folding {
				out[len(out)-1].value += " " + strings.TrimSpace(line)
			}
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		folding = ok
		if ok {
			out = append(out, field{strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(value)})
		}
	}
	return out
}

func parseDate(s string) time.Time {
	t, err := mail.ParseDate(strings.TrimSpace(s))
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// addressParser accepts display names in any charset: only the address itself
// matters, and an unknown charset would otherwise fail the whole field.
var addressParser = mail.AddressParser{WordDecoder: &mime.WordDecoder{
	CharsetReader: func(_ string, r io.Reader) (io.Reader, error) { return r, nil },
}}

var (
	quotedRE = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	angleRE  = regexp.MustCompile(`<[^<>@]*@([^<>@\s]+)\s*>`)
	bareRE   = regexp.MustCompile(`[^\s<>"(),;:@]+@([^\s<>"(),;:@]+)`)
)

func addressDomains(value string) []string {
	var domains []string
	if list, err := addressParser.ParseList(value); err == nil {
		for _, a := range list {
			if i := strings.LastIndexByte(a.Address, '@'); i >= 0 {
				domains = append(domains, strings.ToLower(a.Address[i+1:]))
			}
		}
		return domains
	}
	// Fall back to a rough match. Quoted display names are dropped first and
	// addresses in angle brackets win, so a name cannot pose as an address.
	value = quotedRE.ReplaceAllString(value, " ")
	matches := angleRE.FindAllStringSubmatch(value, -1)
	if matches == nil {
		matches = bareRE.FindAllStringSubmatch(value, -1)
	}
	for _, m := range matches {
		domains = append(domains, strings.ToLower(m[1]))
	}
	return domains
}
