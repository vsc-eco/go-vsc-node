package common

import "strings"

// HiveMaxMemoSize is mainnet HIVE_MAX_MEMO_SIZE (2048): hived takes a memo of
// at most 2047 bytes ("String is too large. Size: 2048, Max: 2047").
const HiveMaxMemoSize = 2048

// IsValidHiveAccountName is hived's account-name rule, as measured on a real
// hived (2026-11-10, F04): 3 to 16 characters in dot-separated segments of at
// least 3, each starting with a letter, ending with a letter or digit, holding
// only letters, digits and hyphens ("a--bc" passes; "ab.cde", "abc.de",
// "abc-.def" are refused). Never stricter than hived, so every account Hive
// can hold passes.
func IsValidHiveAccountName(name string) bool {
	if len(name) < 3 || len(name) > 16 {
		return false
	}
	for _, seg := range strings.Split(name, ".") {
		if len(seg) < 3 || seg[0] < 'a' || seg[0] > 'z' {
			return false
		}
		if last := seg[len(seg)-1]; !(last >= 'a' && last <= 'z' || last >= '0' && last <= '9') {
			return false
		}
		for i := 1; i < len(seg)-1; i++ {
			if c := seg[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}
