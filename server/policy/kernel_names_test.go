package policy_test

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/felinics/memoh/v2/server/policy"
)

const ruleKernelNoCommercialLiterals = "rule1_kernel_no_commercial_literals"

var (
	forbiddenKernelLiteralPrefixes = []string{
		"billing.",
		"support.",
		"ops.",
		"audit.",
		"telegram.",
		"announcements.",
		"referrals.",
		"webhooks.",
	}

	forbiddenKernelLiteralTokens = []string{
		"billing",
		"stripe",
		"airwallex",
		"telegram",
		"resend",
		"svix",
		"invoice",
		"invoices",
		"wallet",
		"wallets",
		"waitlist",
		"sandbox",
		"sandboxes",
		"memoh_dev",
	}
)

func TestKernelNamesForbidsMemohDevLiteral(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"memoh_dev", "memoh_dev_access", "MEMOH_DEV_KEY", "prefix-memoh_dev"} {
		if term, forbidden := findForbiddenKernelStringLiteral(bad); !forbidden || term != "memoh_dev" {
			t.Errorf("findForbiddenKernelStringLiteral(%q) = (%q, %v), want (\"memoh_dev\", true)", bad, term, forbidden)
		}
	}
	for _, bad := range []string{"announcements.not_found", "referrals.code_invalid", "webhooks.delivery_failed", "/webhooks/v1/email/resend", "svix-signature"} {
		if _, forbidden := findForbiddenKernelStringLiteral(bad); !forbidden {
			t.Errorf("expected findForbiddenKernelStringLiteral(%q) to be rejected", bad)
		}
	}
	for _, allowed := range []string{
		"X-Memoh-Tenant-ID",
		"X-Memoh-Internal-Token",
		"github.com/felinics/memoh/v2/server/kernel/storage",
		"memoh.crypto.keyring.v1",
		"webhook.provider",
		"/webhooks/acme",
		"webhook receiver is at capacity",
	} {
		if term, forbidden := findForbiddenKernelStringLiteral(allowed); forbidden {
			t.Errorf("findForbiddenKernelStringLiteral(%q) = (%q, true), want allowed", allowed, term)
		}
	}
}

// --- Rule 1: kernel/ zero commercial or vendor string literals ---

func checkRule1KernelAST(pf parsedGoFile) []policy.Violation {
	if strings.HasSuffix(pf.relPath, "_test.go") {
		return nil
	}
	var out []policy.Violation

	ast.Inspect(pf.astFile, func(n ast.Node) bool {
		if _, isImp := n.(*ast.ImportSpec); isImp {
			return false
		}
		node, ok := n.(*ast.BasicLit)
		if !ok || node.Kind != token.STRING {
			return true
		}
		val, err := strconv.Unquote(node.Value)
		if err != nil {
			return true
		}
		if term, bad := findForbiddenKernelStringLiteral(val); bad {
			pos := pf.fset.Position(node.Pos())
			out = append(out, policy.Violation{
				Rule:    ruleKernelNoCommercialLiterals,
				File:    pf.relPath,
				Line:    pos.Line,
				Message: fmt.Sprintf("string literal %q in kernel contains commercial or internal term %q", val, term),
			})
		}
		return true
	})

	return out
}

func findForbiddenKernelStringLiteral(s string) (string, bool) {
	lower := strings.ToLower(s)
	for _, prefix := range forbiddenKernelLiteralPrefixes {
		if containsBoundaryPrefix(lower, prefix) {
			return prefix, true
		}
	}
	tokens := policy.SplitIdentifierTokens(s)
	for _, forbidden := range forbiddenKernelLiteralTokens {
		if strings.ContainsRune(forbidden, '_') {
			if containsBoundaryPrefix(lower, forbidden) {
				return forbidden, true
			}
			continue
		}
		if slices.Contains(tokens, forbidden) {
			return forbidden, true
		}
	}
	return "", false
}

func containsBoundaryPrefix(lower, prefix string) bool {
	for offset := 0; offset < len(lower); {
		rel := strings.Index(lower[offset:], prefix)
		if rel < 0 {
			return false
		}
		idx := offset + rel
		if idx == 0 {
			return true
		}
		prev := rune(lower[idx-1])
		if !unicode.IsLetter(prev) && !unicode.IsDigit(prev) {
			return true
		}
		offset = idx + 1
	}
	return false
}
