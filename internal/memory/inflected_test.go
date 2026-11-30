package memory

import (
	"strings"
	"testing"
)

// inflectedBefore is 2.5.1's inflected, kept to pin the rewrite.
func inflectedBefore(base, word string) bool {
	if len(base) < 4 {
		return false
	}
	for _, r := range base + word {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	for _, suffix := range []string{"s", "es", "ed", "ing"} {
		if word == base+suffix {
			return true
		}
	}
	return strings.HasSuffix(base, "e") && (word == base+"d" || word == strings.TrimSuffix(base, "e")+"ing")
}

// The allocation-free inflected answers exactly as 2.5.1's did.
func TestInflectedUnchanged(t *testing.T) {
	words := []string{"use", "used", "uses", "using", "store", "stored", "stores", "storing", "storeing", "storeed", "page", "paged", "pages", "paging", "pageing", "walk", "walks", "walked", "walking", "walkes", "box", "boxes", "Store", "stor", "stored2", "née", "nées", "free", "freed", "freeing", "freing", "ab", "abcd", "abcde", "abcdes", "abcding", "abcdeing", "e", "", "rate", "rating", "rated", "rates", "ratees"}
	for _, a := range words {
		for _, b := range words {
			if inflected(a, b) != inflectedBefore(a, b) {
				t.Fatalf("inflected(%q, %q) = %v, was %v", a, b, inflected(a, b), inflectedBefore(a, b))
			}
		}
	}
}
