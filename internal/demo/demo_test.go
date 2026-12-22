package demo_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/gmaique/prtab/internal/demo"
)

func TestDemoIsDeterministicAndAttributesEverything(t *testing.T) {
	var first, second bytes.Buffer
	if err := demo.Run(&first, ""); err != nil {
		t.Fatal(err)
	}
	if err := demo.Run(&second, ""); err != nil {
		t.Fatal(err)
	}
	if first.String() != second.String() {
		t.Error("two runs printed different output")
	}
	for _, want := range []string{
		"stored 150 API requests",
		"looked up 7 commits and branches on GitHub, 5 resolved to a pull request",
		"closed without merge",
		"acme/checkout-api#42",
		"acme/checkout-api#47", // resolved through the branch: its commit was amended before the push
		"acme/storefront@feat/dark-mode (no PR)",
		"acme/storefront (unattributed)",
		"### Agent cost for this PR:",
	} {
		if !strings.Contains(first.String(), want) {
			t.Errorf("demo output misses %q", want)
		}
	}
}
