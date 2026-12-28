package k0rdent

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const probePrefix = "request body=client_secret="
const probeSuffix = "&grant_type=client_credentials; request failed"
const probeDecodeDepth = 4

func TestDiagnosticRedactionEncodingProbe(t *testing.T) {
	freshDiagnosticSecrets(t)
	misses := map[string]int{}
	rng := rand.New(rand.NewPCG(8, 0))
	for i := range 3000 {
		secret := probeSecret(rng, i)
		RegisterDiagnosticSecret(secret)
		for name, encode := range probeEncoders {
			text := probePrefix + encode(secret) + probeSuffix
			got := RedactDiagnosticText(text)
			if !strings.HasPrefix(got, probePrefix) || !strings.HasSuffix(got, probeSuffix) ||
				!strings.Contains(got, "[REDACTED]") || probeDecodedContains(strings.TrimSuffix(strings.TrimPrefix(got, probePrefix), probeSuffix), secret, probeDecodeDepth) {
				misses[name]++
			}
		}
		UnregisterDiagnosticSecret(secret)
	}
	totalMisses := 0
	for _, count := range misses {
		totalMisses += count
	}
	t.Logf("45,000 positives, %d misses", totalMisses)
	if totalMisses != 0 {
		t.Errorf("failures by encoder: %v", misses)
	}
}

func TestDiagnosticRedactionEncodingDecoys(t *testing.T) {
	freshDiagnosticSecrets(t)
	counts := decoyProbeCounts{
		falseRedactions: map[string]int{},
		misses:          map[string]int{},
	}
	rng := rand.New(rand.NewPCG(88, 0))
	for i := range 3000 {
		secret := probeSecret(rng, i)
		RegisterDiagnosticSecret(secret)
		for _, decoy := range probeDecoys(secret) {
			for name, encode := range probeEncoders {
				value := encode(decoy)
				const prefix, suffix = "candidate |", "| request failed"
				text := prefix + value + suffix
				got := RedactDiagnosticText(text)
				bearsSecret := strings.Contains(text, secret) || probeDecodedContains(value, secret, probeDecodeDepth)
				stillBearsSecret := strings.Contains(got, secret) ||
					probeDecodedContains(strings.TrimSuffix(strings.TrimPrefix(got, prefix), suffix), secret, probeDecodeDepth)
				counts.record(name, text, got, bearsSecret, stillBearsSecret)
			}
		}
		const prose = `status: 1 + 2; 50%; path=%2F; newline=\n; note=x+y%2Bz`
		got := RedactDiagnosticText(prose)
		counts.record("prose", prose, got, probeDecodedContains(prose, secret, probeDecodeDepth),
			probeDecodedContains(got, secret, probeDecodeDepth))
		UnregisterDiagnosticSecret(secret)
	}
	t.Logf("%d true negatives, %d changed", 93000-counts.secretBearing, counts.changed)
	t.Logf("%d secret-bearing decoys, %d redacted", counts.secretBearing, counts.redacted)
	if counts.changed != 0 {
		t.Errorf("true-negative changes by encoder: %v", counts.falseRedactions)
	}
	if counts.redacted != counts.secretBearing {
		t.Errorf("secret-bearing decoy misses by encoder: %v", counts.misses)
	}
}

type decoyProbeCounts struct {
	secretBearing   int
	redacted        int
	changed         int
	falseRedactions map[string]int
	misses          map[string]int
}

func (c *decoyProbeCounts) record(name, text, got string, bearsSecret, stillBearsSecret bool) {
	if bearsSecret {
		c.secretBearing++
		if got != text && strings.Contains(got, "[REDACTED]") && !stillBearsSecret {
			c.redacted++
		} else {
			c.misses[name]++
		}
	} else if got != text {
		c.changed++
		c.falseRedactions[name]++
	}
}

func probeDecoys(secret string) []string {
	runes := []rune(secret)
	truncated := string(runes[:len(runes)-1])
	middle := len(runes) / 2
	replacement := 'X'
	if runes[middle] == replacement {
		replacement = 'Y'
	}
	runes[middle] = replacement
	return []string{string(runes), truncated}
}

func probeSecret(rng *rand.Rand, index int) string {
	alphabet := []rune(`abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ +%/=&?#"\é-_.~@`)
	length := 8 + rng.IntN(20)
	if index%5 == 0 {
		length = 3 + rng.IntN(5)
	}
	var out strings.Builder
	for i := range length {
		r := alphabet[rng.IntN(len(alphabet))]
		for r == ' ' && (i == 0 || i == length-1 || strings.HasSuffix(out.String(), " ")) {
			r = alphabet[rng.IntN(len(alphabet))]
		}
		out.WriteRune(r)
	}
	return out.String()
}

var probeEncoders = map[string]func(string) string{
	"plain":                 func(s string) string { return s },
	"go-quoted":             strconv.Quote,
	"go-quoted-ascii":       strconv.QuoteToASCII,
	"json":                  probeJSON,
	"form":                  url.QueryEscape,
	"path":                  url.PathEscape,
	"all-percent":           probePercent,
	"form-in-percent":       func(s string) string { return probePercent(url.QueryEscape(s)) },
	"form-in-percent-twice": func(s string) string { return probePercent(probePercent(url.QueryEscape(s))) },
	"go-quoted-form":        func(s string) string { return strconv.Quote(url.QueryEscape(s)) },
	"json-form":             func(s string) string { return probeJSON(url.QueryEscape(s)) },
	"form-of-go-quoted":     func(s string) string { return url.QueryEscape(strconv.Quote(s)) },
	"mixed-form":            probeMixed,
	"go-quoted-mixed":       func(s string) string { return strconv.Quote(probeMixed(s)) },
	"percent-of-mixed":      func(s string) string { return probePercent(probeMixed(s)) },
}

func probeJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func probePercent(s string) string {
	var out strings.Builder
	for i := range len(s) {
		fmt.Fprintf(&out, "%%%02X", s[i])
	}
	return out.String()
}

func probeMixed(s string) string {
	rng := rand.New(rand.NewPCG(uint64(len(s)), 8))
	var out strings.Builder
	for i := range len(s) {
		switch b, form := s[i], rng.IntN(3); {
		case b == ' ' && form == 0:
			out.WriteByte('+')
		case form == 1 || b == '+' || b == '%':
			fmt.Fprintf(&out, "%%%02X", b)
		case form == 2:
			fmt.Fprintf(&out, "%%%02x", b)
		default:
			out.WriteByte(b)
		}
	}
	return out.String()
}

// Match a complete double-quoted span, including any escaped delimiters.
var probeQuotedSpan = regexp.MustCompile(`"([^"\\]|\\.)*"`)

func probeDecodedContains(value, secret string, depth int) bool {
	if strings.Contains(value, secret) {
		return true
	}
	if depth == 0 {
		return false
	}
	for _, decode := range []func(string) (string, error){url.QueryUnescape, url.PathUnescape} {
		decoded, err := decode(value)
		if err == nil && decoded != value && probeDecodedContains(decoded, secret, depth-1) {
			return true
		}
	}
	for _, span := range probeQuotedSpan.FindAllStringIndex(value, -1) {
		start, end := span[0], span[1]
		quoted := value[start:end]
		unquoted, goErr := strconv.Unquote(quoted)
		if goErr == nil && probeUnquotedContains(value, unquoted, secret, start, end, depth-1) {
			return true
		}
		var jsonString string
		if err := json.Unmarshal([]byte(quoted), &jsonString); err == nil && (goErr != nil || jsonString != unquoted) {
			if probeUnquotedContains(value, jsonString, secret, start, end, depth-1) {
				return true
			}
		}
	}
	return false
}

func probeUnquotedContains(value, decoded, secret string, start, end, depth int) bool {
	if probeDecodedContains(decoded, secret, depth) {
		return true
	}
	// The decoded bytes can also match with a delimiter or neighboring text.
	if value[start+1:end-1] == decoded {
		return false
	}
	return probeDecodedContains(value[:start+1]+decoded+value[end-1:], secret, depth)
}

// A run can register many secrets, and every diagnostic goes through the
// redaction. Normalizing each secret again per call made it slow.
func TestRedactionDoesNotNormalizeSecretsAgain(t *testing.T) {
	text := "the platform refused the request"
	allocs := func() float64 { return testing.AllocsPerRun(20, func() { RedactDiagnosticText(text) }) }
	few := allocs()
	for i := range 500 {
		secret := fmt.Sprintf("registered secret number %d", i)
		RegisterDiagnosticSecret(secret)
		t.Cleanup(func() { UnregisterDiagnosticSecret(secret) })
	}
	if many := allocs(); many > few+50 {
		t.Errorf("redacting one text made %.0f allocations with 500 more secrets, and %.0f without them", many, few)
	}
}
