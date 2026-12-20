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

const ruleKernelNoBusinessNouns = "rule1_kernel_no_business_nouns"

var (
	forbiddenKernelNouns = []string{
		"bot",
		"conversation",
		"channel",
		"billing",
		"invoice",
		"wallet",
		"waitlist",
		"sandbox",
		"memoh",
	}

	benignBotWords = []string{
		"both",
		"bottom",
		"bottoms",
		"bottle",
		"bottles",
	}

	forbiddenKernelLiteralPrefixes = []string{
		"billing.",
		"support.",
		"ops.",
		"audit.",
		"telegram.",
		"announcements.",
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
	for _, bad := range []string{"announcements.not_found", "/webhooks/v1/email/resend", "svix-signature"} {
		if _, forbidden := findForbiddenKernelStringLiteral(bad); !forbidden {
			t.Errorf("expected findForbiddenKernelStringLiteral(%q) to be rejected", bad)
		}
	}
	for _, allowed := range []string{"X-Memoh-Tenant-ID", "X-Memoh-Internal-Token", "github.com/felinics/memoh/v2/server/kernel/storage", "memoh.crypto.keyring.v1"} {
		if term, forbidden := findForbiddenKernelStringLiteral(allowed); forbidden {
			t.Errorf("findForbiddenKernelStringLiteral(%q) = (%q, true), want allowed", allowed, term)
		}
	}
}

// --- Rule 1: kernel/ zero business nouns ---

func checkRule1KernelAST(pf parsedGoFile) []policy.Violation {
	var out []policy.Violation
	checkStrings := !strings.HasSuffix(pf.relPath, "_test.go")

	// Prevent ImportSpec.Name from being visited twice while still checking explicit import aliases.
	for _, imp := range pf.astFile.Imports {
		if imp.Name != nil && imp.Name.Name != "_" && imp.Name.Name != "." {
			if noun, bad := findForbiddenKernelNoun(imp.Name.Name); bad {
				pos := pf.fset.Position(imp.Name.Pos())
				out = append(out, policy.Violation{
					Rule:    ruleKernelNoBusinessNouns,
					File:    pf.relPath,
					Line:    pos.Line,
					Message: fmt.Sprintf("import alias %q in kernel contains domain-specific noun %q", imp.Name.Name, noun),
				})
			}
		}
	}

	ast.Inspect(pf.astFile, func(n ast.Node) bool {
		if _, isImp := n.(*ast.ImportSpec); isImp {
			return false
		}
		switch node := n.(type) {
		case *ast.Ident:
			if noun, bad := findForbiddenKernelNoun(node.Name); bad {
				pos := pf.fset.Position(node.Pos())
				out = append(out, policy.Violation{
					Rule:    ruleKernelNoBusinessNouns,
					File:    pf.relPath,
					Line:    pos.Line,
					Message: fmt.Sprintf("identifier %q in kernel contains domain-specific noun %q", node.Name, noun),
				})
			}
		case *ast.BasicLit:
			if !checkStrings || node.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(node.Value)
			if err != nil {
				return true
			}
			if term, bad := findForbiddenKernelStringLiteral(val); bad {
				pos := pf.fset.Position(node.Pos())
				out = append(out, policy.Violation{
					Rule:    ruleKernelNoBusinessNouns,
					File:    pf.relPath,
					Line:    pos.Line,
					Message: fmt.Sprintf("string literal %q in kernel contains domain-specific term %q", val, term),
				})
			}
		}
		return true
	})

	return out
}

func findForbiddenKernelNoun(s string) (string, bool) {
	lower := strings.ToLower(s)
	tokens := policy.SplitIdentifierTokens(s)

	for _, noun := range forbiddenKernelNouns {
		if noun == "bot" {
			for _, tok := range tokens {
				if tok == "bot" || tok == "bots" {
					return "bot", true
				}
				if strings.Contains(tok, "bot") && !slices.Contains(benignBotWords, tok) {
					return "bot", true
				}
			}
			continue
		}
		if strings.Contains(lower, noun) {
			return noun, true
		}
	}
	return "", false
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
