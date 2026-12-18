package approval

import (
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// maxNesting bounds recursive classification through sh -c / eval / xargs so
// a hostile command cannot drive unbounded parser recursion.
const maxNesting = 6

// word is a shell word with its literal text. lit is false when the word
// contains an expansion, substitution or glob we cannot evaluate statically.
type word struct {
	text string
	lit  bool
}

type redirectInfo struct {
	write  bool
	target word
}

type classifier struct {
	depth int
	best  Assessment
}

// add merges one component assessment into the running maximum. When two
// destructive components have different categories or scopes, a similar
// grant cannot safely cover both, so the merged result is never Similar.
func (c *classifier) add(a Assessment) {
	if a.Risk == "" {
		return
	}
	cur := c.best
	if cur.Risk == "" {
		c.best = a
		return
	}
	switch {
	case riskRank(a.Risk) > riskRank(cur.Risk):
		c.best = a
	case riskRank(a.Risk) == riskRank(cur.Risk):
		if cur.Category != a.Category || cur.Scope != a.Scope || cur.Similar != a.Similar {
			cur.Similar = false
			cur.Scope = ""
		}
		c.best = cur
	}
}

// assessWithAST parses cmd as shell syntax and grades every command, command
// substitution, redirect and function declaration. The boolean reports
// whether parsing succeeded; callers fall back to unparsed handling when it
// did not.
func assessWithAST(cmd string, depth int) (Assessment, bool) {
	if depth > maxNesting {
		return Assessment{
			Risk:     RiskUnknown,
			Category: "dynamic-code",
			Reason:   "command nesting is too deep to classify statically",
		}, true
	}
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.KeepComments(false))
	file, err := parser.Parse(strings.NewReader(cmd), "")
	if err != nil {
		return Assessment{}, false
	}
	c := &classifier{depth: depth}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.FuncDecl:
			if n.Name != nil && n.Name.Value == ":" {
				c.add(Assessment{Risk: RiskCritical, Category: "host", Reason: "fork bomb"})
			}
		case *syntax.Stmt:
			for _, r := range n.Redirs {
				if redirect, ok := parseRedirect(r); ok {
					c.add(classifyRedirect(redirect, depth))
				}
			}
		case *syntax.CallExpr:
			c.add(classifyWords(wordsFrom(n.Args), depth))
		}
		return true
	})
	if c.best.Risk == "" {
		return Assessment{Risk: RiskReadonly}, true
	}
	return c.best, true
}

func wordsFrom(args []*syntax.Word) []word {
	out := make([]word, 0, len(args))
	for _, arg := range args {
		text, lit := wordLiteral(arg)
		out = append(out, word{text: text, lit: lit})
	}
	return out
}

// wordLiteral extracts an unquoted literal word. Any expansion, command
// substitution, arithmetic or process substitution makes it non-literal.
func wordLiteral(w *syntax.Word) (string, bool) {
	if w == nil {
		return "", false
	}
	var b strings.Builder
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(p.Value)
		case *syntax.SglQuoted:
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", false
				}
				b.WriteString(lit.Value)
			}
		default:
			return "", false
		}
	}
	return b.String(), true
}

// parseRedirect reports whether r is a file-writing redirect and extracts its
// literal target when the syntax allows it.
func parseRedirect(r *syntax.Redirect) (redirectInfo, bool) {
	if r == nil {
		return redirectInfo{}, false
	}
	switch r.Op {
	case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.AppClob,
		syntax.RdrInOut, syntax.RdrAll, syntax.RdrAllClob,
		syntax.AppAll, syntax.AppAllClob:
		text, lit := wordLiteral(r.Word)
		return redirectInfo{write: true, target: word{text: text, lit: lit}}, true
	case syntax.DplOut:
		// >&n duplicates a file descriptor when the target is numeric; a
		// non-numeric target writes a file in bash.
		text, lit := wordLiteral(r.Word)
		if lit && isNumeric(text) {
			return redirectInfo{}, false
		}
		return redirectInfo{write: true, target: word{text: text, lit: lit}}, true
	}
	return redirectInfo{}, false
}

func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// assessShellString classifies a literal script string (sh -c, eval, su -c).
// Unparseable inner scripts are unknown rather than silently safe.
func assessShellString(script string, depth int) Assessment {
	if strings.TrimSpace(script) == "" {
		return Assessment{Risk: RiskReadonly}
	}
	a, ok := assessWithAST(script, depth+1)
	if !ok {
		return Assessment{
			Risk:     RiskUnknown,
			Category: "parse-error",
			Reason:   "nested shell script could not be parsed; inspect it before running",
		}
	}
	return a
}
