package message

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func parse(lines ...string) Info { return Parse([]byte(strings.Join(lines, "\r\n") + "\r\n\r\n")) }

func TestFromDomains(t *testing.T) {
	for name, tc := range map[string]struct {
		from string
		want []string
	}{
		"plain":             {"shop_at_example.com_me@alias.example", []string{"alias.example"}},
		"name and case":     {`Shop <a@ALIAS.example>`, []string{"alias.example"}},
		"name looks alike":  {`"x@alias.example" <a@example.com>`, []string{"example.com"}},
		"similar domain":    {`a@notalias.example`, []string{"notalias.example"}},
		"several":           {`a@example.com, B <b@alias.example>`, []string{"example.com", "alias.example"}},
		"utf-8 name":        {`=?UTF-8?B?7ZWc6rWt?= <a@alias.example>`, []string{"alias.example"}},
		"euc-kr name":       {`=?EUC-KR?B?x9GxuQ==?= <a@alias.example>`, []string{"alias.example"}},
		"ks_c_5601 quoted":  {`"=?ks_c_5601-1987?B?x9GxuQ==?=" <a@alias.example>`, []string{"alias.example"}},
		"raw 8-bit name":    {"\xc7\xd1\xb1\xb9 <a@alias.example>", []string{"alias.example"}},
		"broken name":       {`Shop, Inc. [KR] <a@alias.example>`, []string{"alias.example"}},
		"broken and forged": {`"x@alias.example" [KR] <a@example.com>`, []string{"example.com"}},
		"folded":            {"A very long name\r\n <a@alias.example>", []string{"alias.example"}},
		"empty":             {"", nil},
	} {
		t.Run(name, func(t *testing.T) {
			if got := parse("From: " + tc.from).FromDomains; !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTimePriority(t *testing.T) {
	top := "Received: from a by mx.example.com with ESMTP id 1;\r\n\tSat, 26 Dec 2026 12:00:00 +0900 (KST)"
	older := "Received: from b by a; Sat, 26 Dec 2026 01:00:00 +0000"
	date := "Date: Fri, 25 Dec 2026 00:00:00 +0000"
	internal := time.Date(2026, 12, 26, 5, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		info     Info
		internal time.Time
		want     time.Time
		source   string
	}{
		"topmost received":   {parse(top, older, date), internal, time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC), "received"},
		"bad top, no lower":  {parse("Received: from a by b", older, date), internal, internal, "internaldate"},
		"date as last":       {parse(date), time.Time{}, time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC), "date"},
		"nothing usable":     {parse("Date: yesterday"), time.Time{}, time.Time{}, "unknown"},
		"garbage before top": {parse("this line is broken", top), internal, time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC), "received"},
	} {
		t.Run(name, func(t *testing.T) {
			got, source := tc.info.Time(tc.internal)
			if !got.Equal(tc.want) || source != tc.source {
				t.Errorf("got %v from %s, want %v from %s", got, source, tc.want, tc.source)
			}
		})
	}
}

func TestHashSeparatesDeliveries(t *testing.T) {
	a := parse("Received: by x; Sat, 26 Dec 2026 01:00:00 +0000", "Message-ID: <1@x>", "To: a@alias.example")
	b := parse("Received: by x; Sat, 26 Dec 2026 01:00:01 +0000", "Message-ID: <1@x>", "To: b@alias.example")
	if a.Hash == b.Hash {
		t.Error("two deliveries with the same Message-ID must differ")
	}
	if Parse([]byte("From: a@b.c\r\n")).Hash != Parse([]byte("From: a@b.c\r\n\r\n")).Hash {
		t.Error("trailing blank lines must not matter")
	}
}
