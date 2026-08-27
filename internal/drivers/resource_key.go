package drivers

import "strings"

// ProviderResourceKey removes Core's stable AWS account prefix from a driver
// virtual-object key. Most drivers should use the full key for ownership tags
// and idempotency. This helper is only for code that must parse the
// provider-native key or derive a provider-visible resource name from it.
func ProviderResourceKey(key string) string {
	trimmed := strings.TrimSpace(key)
	accountID, providerKey, ok := strings.Cut(trimmed, "~")
	if !ok || !isAWSAccountID(accountID) || strings.TrimSpace(providerKey) == "" {
		return trimmed
	}
	return providerKey
}

func isAWSAccountID(value string) bool {
	if len(value) != 12 {
		return false
	}
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}
