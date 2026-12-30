package testpostgres

import (
	"strings"
	"testing"
)

func TestNewSchemaName(t *testing.T) {
	name, err := NewSchemaName("case_1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(name, "case_1_") {
		t.Fatalf("schema name %q does not preserve prefix", name)
	}
	if len(name) > 63 {
		t.Fatalf("schema name %q exceeds PostgreSQL identifier length", name)
	}
	if name2, err := NewSchemaName("case_1"); err != nil {
		t.Fatal(err)
	} else if name == name2 {
		t.Fatal("schema names unexpectedly collided")
	}

	for _, prefix := range []string{"", "9bad", "bad-name", strings.Repeat("x", 41)} {
		if prefix == "" {
			continue
		}
		if _, err := NewSchemaName(prefix); err == nil {
			t.Fatalf("NewSchemaName(%q) unexpectedly succeeded", prefix)
		}
	}
}

func TestQuoteIdentifier(t *testing.T) {
	quoted, err := QuoteIdentifier(`a"b`)
	if err != nil {
		t.Fatal(err)
	}
	if quoted != `"a""b"` {
		t.Fatalf("quoted identifier = %q", quoted)
	}
	if _, err := QuoteIdentifier("bad\x00name"); err == nil {
		t.Fatal("NUL-containing identifier unexpectedly accepted")
	}
}
