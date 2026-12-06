package autoactions

import "testing"

func TestQualifiedAccountRequiresScoreAndTopicEvidence(t *testing.T) {
	tests := []struct {
		name    string
		account map[string]any
		want    bool
	}{
		{"two topics", map[string]any{"score": 55, "intel_topics": "iPaaS, Revenue operations"}, true},
		{"named provider", map[string]any{"score": 51, "intel_topics": "MuleSoft"}, true},
		{"one unrelated topic", map[string]any{"score": 70, "intel_topics": "Hiring"}, false},
		{"blank score", map[string]any{"intel_topics": "iPaaS, Revenue operations"}, false},
		{"low score", map[string]any{"score": 49, "intel_topics": "MuleSoft"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := qualifiedAccount(tt.account, []string{"MuleSoft", "Boomi"}); got != tt.want {
				t.Fatalf("qualifiedAccount() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAccountAndRoleKeysStayStable(t *testing.T) {
	if accountKey("Example Ltd", "https://www.Example.com/path") != accountKey("Renamed", "example.com") {
		t.Fatal("website form and company rename should resolve to one account")
	}
	if roleSetKey([]string{"CIO", "VP Integration"}) != roleSetKey([]string{"cio", "vp integration"}) {
		t.Fatal("role case should not trigger a new search")
	}
}
