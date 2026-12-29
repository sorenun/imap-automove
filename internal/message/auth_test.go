package message

import (
	"fmt"
	"slices"
	"testing"
)

func TestAuthenticated(t *testing.T) {
	const (
		from   = "From: Shop <a@alias.example>"
		prefix = "Authentication-Results: mx.example.com; "
	)
	for name, tc := range map[string]struct {
		lines []string
		want  bool
	}{
		"dmarc pass":           {[]string{prefix + "dmarc=pass (p=REJECT sp=NONE) header.from=alias.example", from}, true},
		"dkim pass":            {[]string{prefix + "dkim=pass (2048-bit key) header.d=alias.example header.s=k header.b=ab/+c==", from}, true},
		"dkim identity only":   {[]string{prefix + "dkim=pass header.i=@alias.example header.s=k", from}, true},
		"dkim of parent":       {[]string{prefix + "dkim=pass header.d=example.org", "From: a@sub.example.org"}, true},
		"second signature":     {[]string{prefix + "dkim=fail header.d=x.org; dkim=pass header.d=alias.example", from}, true},
		"case, version, folds": {[]string{"authentication-results: MX.example.com 1;\r\n\tDMARC/1=Pass\r\n\theader.from=ALIAS.example", from}, true},
		"other field of server": {[]string{"Authentication-Results: spf.example.com; spf=pass smtp.mailfrom=alias.example",
			prefix + "dmarc=pass header.from=alias.example", from}, true},

		"no result":            {[]string{from}, false},
		"no sender":            {[]string{prefix + "dmarc=pass header.from=alias.example"}, false},
		"none":                 {[]string{"Authentication-Results: mx.example.com; none", from}, false},
		"dmarc fail":           {[]string{prefix + "dmarc=fail header.from=alias.example", from}, false},
		"spf only":             {[]string{prefix + "spf=pass smtp.mailfrom=alias.example", from}, false},
		"unknown server":       {[]string{"Authentication-Results: mx.evil.example; dmarc=pass header.from=alias.example", from}, false},
		"nameless server":      {[]string{"Authentication-Results: dmarc=pass header.from=alias.example", from}, false},
		"signed by other":      {[]string{prefix + "dkim=pass header.d=evil.example", from}, false},
		"similar domain":       {[]string{prefix + "dkim=pass header.d=example", "From: a@notexample"}, false},
		"signed by subdomain":  {[]string{prefix + "dkim=pass header.d=user.alias.example", from}, false},
		"forged lower field":   {[]string{prefix + "dkim=none", prefix + "dmarc=pass header.from=alias.example", from}, false},
		"forged after broken":  {[]string{prefix + "spf=pass (oops", prefix + "dmarc=pass header.from=alias.example", from}, false},
		"second from address":  {[]string{prefix + "dmarc=pass header.from=evil.example", "From: a@evil.example, b@alias.example"}, false},
		"second from field":    {[]string{prefix + "dmarc=pass header.from=evil.example", "From: a@evil.example", from}, false},
		"injected in comment":  {[]string{prefix + `spf=pass (domain of x; dmarc=pass header.from=alias.example) smtp.mailfrom=x`, from}, false},
		"injected in quotes":   {[]string{prefix + `spf=pass smtp.mailfrom="x; dmarc=pass header.from=alias.example "@evil.example`, from}, false},
		"quoted identity":      {[]string{prefix + `dkim=pass header.i="x@alias.example"@evil.example`, from}, false},
		"escaped parenthesis":  {[]string{prefix + `spf=pass (x\); dmarc=pass header.from=alias.example ;) smtp.mailfrom=x`, from}, false},
		"injected before fail": {[]string{prefix + `spf=pass (x); dmarc=pass header.from=alias.example; dmarc=fail header.from=alias.example`, from}, false},
	} {
		t.Run(name, func(t *testing.T) {
			for _, check := range []bool{false, true} {
				if got := parse(tc.lines...).Authenticated([]string{"mx.example.com"}, check); got != tc.want {
					t.Errorf("check forwarded %v: got %v, want %v", check, got, tc.want)
				}
			}
		})
	}
}

// Some providers use a different name for each check and add one field per DKIM
// signature. An alias service leaves its own results further down.
func TestAuthenticatedWithSplitResults(t *testing.T) {
	info := parse(
		"Received: from out1.alias.example by mx.example.com; Sat, 26 Dec 2026 01:00:01 +0000",
		"Authentication-Results: arc.example.com; arc=pass",
		"Authentication-Results: dmarc.example.com; dmarc=pass header.from=alias.example",
		`Authentication-Results: dkim.example.com; dkim=fail reason="body hash did not verify" header.d=shop.example header.i=@shop.example header.b=a1`,
		"Authentication-Results: dkim.example.com; dkim=pass header.d=alias.example header.i=@alias.example header.b=b2",
		"Authentication-Results: spf.example.com; spf=pass (spf.example.com: domain of b0=1=a@alias.example designates 192.0.2.1 as permitted sender) smtp.mailfrom=b0=1=a@alias.example",
		"Received: from mail.shop.example by in1.alias.example; Sat, 26 Dec 2026 01:00:00 +0000",
		"Authentication-Results: out1.alias.example; dkim=pass header.i=@shop.example header.b=a1; dmarc=pass (p=NONE arc=none) header.from=shop.example header.d=shop.example",
		"From: Shop <info_at_shop.example_me@alias.example>",
	)
	for server, want := range map[string]bool{
		"dmarc.example.com":  true,
		"dkim.example.com":   false, // only the topmost field counts
		"spf.example.com":    false,
		"out1.alias.example": false, // verified the original sender instead
	} {
		if got := info.Authenticated([]string{server}, true); got != want {
			t.Errorf("%s: got %v, want %v", server, got, want)
		}
	}
}

// An alias service makes its own address the verified sender. Whether the
// original sender was forged is only known from its results further down.
func TestAuthenticatedWithRelay(t *testing.T) {
	const (
		trusted = "Authentication-Results: mx.example.com; dmarc=pass header.from=alias.example"
		relay   = "Authentication-Results: out1.alias.example; "
		arc     = "ARC-Authentication-Results: i=1; out1.alias.example; "
		from    = "From: Shop <info_at_shop.example_me@alias.example>"
	)
	for name, tc := range map[string]struct {
		lines []string
		want  bool
	}{
		"genuine":              {[]string{trusted, relay + "dmarc=pass (p=NONE) header.from=shop.example", arc + "dmarc=pass header.from=shop.example", from}, true},
		"domain has no policy": {[]string{trusted, relay + "spf=fail smtp.mailfrom=shop.example; dmarc=none header.from=shop.example", from}, true},
		"later server failed":  {[]string{"Authentication-Results: inner.example.com; dmarc=fail header.from=alias.example", trusted, from}, true},
		"sealed by trusted":    {[]string{"ARC-Authentication-Results: i=2; mx.example.com; dmarc=pass header.from=alias.example", trusted, from}, true},

		"forged":               {[]string{trusted, relay + "dkim=none; spf=fail smtp.mailfrom=x; dmarc=fail (p=NONE) header.from=shop.example", from}, false},
		"forged, only in arc":  {[]string{trusted, arc + "dmarc=fail header.from=shop.example", from}, false},
		"forged, no name":      {[]string{trusted, "Authentication-Results: dmarc=fail header.from=shop.example", from}, false},
		"forged, own pass":     {[]string{trusted, relay + "dmarc=pass header.from=shop.example", relay + "dmarc=fail header.from=shop.example", from}, false},
		"forged, open comment": {[]string{trusted, relay + `spf=fail (domain of "a(b"@evil.example) smtp.mailfrom=x; dmarc=fail header.from=shop.example`, from}, false},
		"forged, open quote":   {[]string{trusted, relay + `spf=fail smtp.mailfrom="x; dmarc=fail header.from=shop.example`, from}, false},
		"pass only in arc":     {[]string{"ARC-Authentication-Results: i=1; mx.example.com; dmarc=pass header.from=alias.example", from}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := parse(tc.lines...).Authenticated([]string{"mx.example.com"}, true); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// Without the check, results from before the trusted server change nothing, but
// its own failure still counts.
func TestAuthenticatedIgnoresForwardedFailure(t *testing.T) {
	const (
		result = "Authentication-Results: mx.example.com; dmarc=%s header.from=alias.example"
		from   = "From: Shop <info_at_shop.example_me@alias.example>"
	)
	pass, fail := fmt.Sprintf(result, "pass"), fmt.Sprintf(result, "fail")
	for name, tc := range map[string]struct {
		lines []string
		want  bool
	}{
		"relay failed":        {[]string{pass, "Authentication-Results: out1.alias.example; dmarc=fail header.from=shop.example", from}, true},
		"relay failed in arc": {[]string{pass, "ARC-Authentication-Results: i=1; out1.alias.example; dmarc=fail header.from=shop.example", from}, true},
		"nameless failed":     {[]string{pass, "Authentication-Results: dmarc=fail header.from=shop.example", from}, true},
		"copy of own name":    {[]string{pass, fail, from}, true},

		"trusted failed":       {[]string{fail, from}, false},
		"trusted failed first": {[]string{fail, pass, from}, false},
		"pass only from relay": {[]string{"Authentication-Results: out1.alias.example; dmarc=pass header.from=alias.example", from}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := parse(tc.lines...).Authenticated([]string{"mx.example.com"}, false); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDMARCFailedBy(t *testing.T) {
	got := parse("Authentication-Results: a.example; dmarc=pass", "Authentication-Results: B.example 1; DMARC/1 = Fail",
		"ARC-Authentication-Results: i=1; b.example; dmarc=fail", "ARC-Authentication-Results: i=1; c.example; dmarc=fail",
		"Authentication-Results: spf=pass; dmarc=fail", "Authentication-Results: d.example; dmarc=failed").DMARCFailedBy()
	if want := []string{"b.example", "c.example", "unnamed"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestAuthServers(t *testing.T) {
	got := parse("Authentication-Results: B.example; none", "Authentication-Results: a.example; none",
		"Authentication-Results: b.example; none", "Authentication-Results: ", "Authentication-Results: (x").AuthServers()
	if want := []string{"b.example", "a.example"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
