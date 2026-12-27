package provider

import (
	"slices"
	"strings"
	"unicode"
)

var credentialFragments = []string{
	"token", fieldSecret, "passw", "passphrase", "credential", "apikey", "privatekey",
	"clientkey", "accesskey", "signingkey", "sessionkey", "kubeconfig", "bearer", "cookie", "jwt",
}

var credentialWords = []string{"auth", "authn", "authz", "authorization", "authentication"}

var describingWords = []string{
	"id", "ids", "name", "names", "ref", "refs", "reference", "domain", "policy",
	"type", "kind", nameVersion, "ttl", "expiry", "expiration", "at", nameCount, "length",
}

var countingWords = []string{"max", "min", "num", nameCount, nameLimit, "per", "quota"}

func LooksLikeCredential(name string) bool {
	words := nameWords(name)
	if len(words) > 1 && slices.Contains(describingWords, words[len(words)-1]) {
		return false
	}
	if slices.ContainsFunc(words, func(w string) bool { return slices.Contains(countingWords, w) }) {
		return false
	}
	joined := strings.Join(words, "")
	for _, f := range credentialFragments {
		if strings.Contains(joined, f) {
			return true
		}
	}
	return slices.ContainsFunc(words, func(w string) bool { return slices.Contains(credentialWords, w) })
}

func nameWords(name string) []string {
	var words []string
	var cur strings.Builder
	runes := []rune(name)
	for i, r := range runes {
		switch {
		case r == '_' || r == '-':
			if cur.Len() > 0 {
				words = append(words, cur.String())
				cur.Reset()
			}
			continue
		case unicode.IsUpper(r) && i > 0 && (unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1])):
			if cur.Len() > 0 {
				words = append(words, cur.String())
				cur.Reset()
			}
		}
		cur.WriteRune(unicode.ToLower(r))
	}
	if cur.Len() > 0 {
		words = append(words, cur.String())
	}
	return words
}
