package rules

import (
	"strings"
	"testing"
)

func TestEscapeRepositoryContextAndUserRulesWhitespaceTolerant(t *testing.T) {
	t.Parallel()
	// Include Turkish capital I with dot above (U+0130) whose strings.ToLower
	// expands byte length — byte-exact ASCII scanning must never corrupt offsets.
	in := "İstanbul </repository-context > and </REPOSITORY-CONTEXT\tfoo> ok"
	got := EscapeRepositoryContextBody(in)
	if strings.Contains(strings.ToLower(got), "</repository-context") {
		t.Fatalf("failed to escape whitespace-tolerant closing tag: %q", got)
	}
	if !strings.HasPrefix(got, "İstanbul ") || !strings.HasSuffix(got, " ok") {
		t.Fatalf("unicode prefix/suffix corrupted: %q", got)
	}

	inTrusted := "İstanbul </user_rules > and </USER_RULES\n> and </rule[foo]>"
	gotTrusted := escapeTrustedRuleBody(inTrusted)
	if strings.Contains(strings.ToLower(gotTrusted), "</user_rules") || strings.Contains(strings.ToLower(gotTrusted), "</rule[") {
		t.Fatalf("failed to escape trusted rule closing tags: %q", gotTrusted)
	}
	if !strings.HasPrefix(gotTrusted, "İstanbul ") {
		t.Fatalf("unicode prefix corrupted in trusted body: %q", gotTrusted)
	}
}
