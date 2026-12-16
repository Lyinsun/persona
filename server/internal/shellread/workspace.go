package shellread

import (
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// OutputQuery accepts a single simple command and exactly one literal output.
// The caller must check the command arguments and the destination separately.
func OutputQuery(line string) ([]string, string, bool) {
	if len(line) > maxCommandBytes || strings.ContainsAny(line, "\x00\r") || strings.Contains(line, "\\\n") {
		return nil, "", false
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(line), "")
	if err != nil || len(file.Stmts) != 1 {
		return nil, "", false
	}
	st := file.Stmts[0]
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) != 0 || len(st.Redirs) != 1 {
		return nil, "", false
	}
	r := st.Redirs[0]
	if r.Op != syntax.RdrOut || r.N != nil && r.N.Value != "2" {
		return nil, "", false
	}
	target, pattern, ok := wordLiteral(r.Word, false)
	if !ok || pattern != noPattern || target == "" {
		return nil, "", false
	}
	st.Redirs = nil
	words, ok := splitStatements(file.Stmts, StreamFilter)
	if !ok {
		return nil, "", false
	}
	return words[0], target, true
}

// Expand only whole path arguments. Uppercase shell variables may affect
// command lookup or have special assignment semantics.
func fixedLoop(st *syntax.Stmt, check func(string) bool) ([][]string, bool) {
	loop := st.Cmd.(*syntax.ForClause)
	list, ok := loop.Loop.(*syntax.WordIter)
	if !ok || loop.Select || loop.Braces || st.Background || st.Coprocess || len(st.Redirs) > 0 || len(list.Items) == 0 || len(list.Items) > 64 || len(loop.Do) == 0 || len(loop.Do) > 16 {
		return nil, false
	}
	name := list.Name.Value
	if name == "" || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" || name == "_" || name == "path" || name == "status" || name == "reply" {
		return nil, false
	}
	var out [][]string
	for _, item := range list.Items {
		value, p, ok := wordLiteral(item, false)
		if !ok || p != noPattern || !loopFile(value) || check != nil && !check(value) {
			return nil, false
		}
		for _, stmt := range loop.Do {
			call, ok := stmt.Cmd.(*syntax.CallExpr)
			if !ok || stmt.Background || stmt.Coprocess || len(stmt.Redirs) > 0 || len(call.Assigns) > 0 || len(call.Args) < 2 {
				return nil, false
			}
			var words []string
			for i, arg := range call.Args {
				v, p, ok := wordLiteral(arg, false)
				if !ok || p != noPattern {
					if i == 0 || !loopVariable(arg, name) {
						return nil, false
					}
					v = value
				}
				words = append(words, v)
			}
			first := 1
			switch words[0] {
			case "cat", "stat", "sha256sum", "wc", "head", "tail":
				if words[0] == "wc" && words[1] == "-l" {
					first++
				}
			case "jq", "grep", "rg":
				if _, _, ok := wordLiteral(call.Args[1], false); !ok || strings.HasPrefix(words[1], "-") {
					return nil, false
				}
				first++
			default:
				return nil, false
			}
			if first >= len(words) || !programReads(words[0], words[1:]) {
				return nil, false
			}
			for _, file := range words[first:] {
				if !loopFile(file) || check != nil && !check(file) {
					return nil, false
				}
			}
			out = append(out, words)
		}
	}
	return out, true
}
func loopFile(s string) bool {
	if strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./-") != "" || strings.HasPrefix(s, "-") {
		return false
	}
	for _, part := range strings.Split(s, "/") {
		if part == "" || strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}
func loopVariable(w *syntax.Word, name string) bool {
	parts := w.Parts
	if len(parts) != 1 {
		return false
	}
	if q, ok := parts[0].(*syntax.DblQuoted); ok {
		if q.Dollar || len(q.Parts) != 1 {
			return false
		}
		parts = q.Parts
	}
	p, ok := parts[0].(*syntax.ParamExp)
	return ok && p.Param.Value == name && !p.Excl && !p.Length && !p.Width && p.Index == nil && p.Slice == nil && p.Repl == nil && p.Names == 0 && p.Exp == nil
}
