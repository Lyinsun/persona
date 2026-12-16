package shellread

import (
	"net/url"
	"strings"
)

func ghShortValueFlags(cmd, sub string) string {
	switch cmd + " " + sub {
	case "pr view", "pr status", "issue view", "issue status":
		return "Rqt"
	case "pr diff":
		return "Re"
	case "pr list":
		return "RqtAaBHlLSs"
	case "pr checks":
		return "Rqti"
	case "issue list":
		return "RqtAalLSsm"
	case "repo view":
		return "qtb"
	case "repo list":
		return "qlLt"
	case "label list":
		return "RqLSt"
	case "search code", "search commits", "search issues", "search repos":
		return "RqLt"
	case "search prs":
		return "RqLBHt"
	case "run view":
		return "Rqtaj"
	case "run list":
		return "RqtbceLsuw"
	case "release list":
		return "RqtLO"
	case "release view":
		return "Rqt"
	case "workflow list":
		return "RqtL"
	case "workflow view":
		return "Rr"
	default:
		return ""
	}
}

// ghLongValueFlag reports whether flag consumes the next argument for the
// given gh <cmd> <sub> subcommand. Boolean [=true|false] flags are excluded so
// they never skip a subsequent --web/-w/--watch/--output/-o flag.
func ghLongValueFlag(cmd, sub, flag string) bool {
	key := cmd + " " + sub
	switch flag {
	case "--jq", "--json", "--template":
		return key != "pr diff" && key != "workflow view"
	case "--repo":
		return key != "repo view" && key != "repo list" && key != "search repos"
	case "--limit":
		switch key {
		case "pr list", "issue list", "repo list", "label list",
			"search code", "search commits", "search issues", "search prs", "search repos",
			"run list", "release list", "workflow list":
			return true
		default:
			return false
		}
	}
	switch key {
	case "pr diff":
		return flag == "--color" || flag == "--exclude"
	case "pr list":
		switch flag {
		case "--app", "--assignee", "--author", "--base", "--head", "--label", "--search", "--state":
			return true
		}
	case "pr checks":
		return flag == "--interval"
	case "issue list":
		switch flag {
		case "--app", "--assignee", "--author", "--label", "--mention", "--milestone", "--search", "--state", "--type":
			return true
		}
	case "repo view":
		return flag == "--branch"
	case "repo list":
		return flag == "--language" || flag == "--topic" || flag == "--visibility"
	case "label list":
		return flag == "--order" || flag == "--search" || flag == "--sort"
	case "search code":
		switch flag {
		case "--extension", "--filename", "--language", "--match", "--owner", "--size":
			return true
		}
	case "search commits":
		switch flag {
		case "--author", "--author-date", "--author-email", "--author-name",
			"--committer", "--committer-date", "--committer-email", "--committer-name",
			"--hash", "--order", "--owner", "--parent", "--sort", "--tree", "--visibility":
			return true
		}
	case "search issues":
		switch flag {
		case "--app", "--assignee", "--author", "--closed", "--commenter", "--comments",
			"--created", "--interactions", "--involves", "--label", "--language", "--match",
			"--mentions", "--milestone", "--order", "--owner", "--project", "--reactions",
			"--search-type", "--sort", "--state", "--team-mentions", "--updated", "--visibility":
			return true
		}
	case "search prs":
		switch flag {
		case "--app", "--assignee", "--author", "--base", "--checks", "--closed", "--commenter",
			"--comments", "--created", "--head", "--interactions", "--involves", "--label",
			"--language", "--match", "--mentions", "--merged-at", "--milestone", "--order",
			"--owner", "--project", "--reactions", "--review", "--review-requested", "--reviewed-by",
			"--sort", "--state", "--team-mentions", "--updated", "--visibility":
			return true
		}
	case "search repos":
		switch flag {
		case "--created", "--followers", "--forks", "--good-first-issues", "--help-wanted-issues",
			"--include-forks", "--language", "--license", "--match", "--number-topics", "--order",
			"--owner", "--size", "--sort", "--stars", "--topic", "--updated", "--visibility":
			return true
		}
	case "run view":
		return flag == "--attempt" || flag == "--job"
	case "run list":
		switch flag {
		case "--branch", "--commit", "--created", "--event", "--status", "--user", "--workflow":
			return true
		}
	case "release list":
		return flag == "--order"
	case "workflow view":
		return flag == "--ref"
	}
	return false
}

func safeReadonlyGHStatus(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-e" || a == "-o" || a == "--exclude" || a == "--org":
			if i+1 >= len(args) {
				return false
			}
			i++
		case strings.HasPrefix(a, "--exclude=") || strings.HasPrefix(a, "--org="):
		case (strings.HasPrefix(a, "-e") || strings.HasPrefix(a, "-o")) && len(a) > 2:
		default:
			return false
		}
	}
	return true
}

// GitHubQuery validates the GitHub CLI subcommand and any value-consuming flags.
func GitHubQuery(args []string) bool {
	if len(args) == 0 {
		return false
	}
	if args[0] == "api" {
		return apiRead(args[1:])
	}
	if args[0] == "status" {
		return safeReadonlyGHStatus(args[1:])
	}
	if len(args) < 2 {
		return false
	}
	switch args[0] {
	case "pr":
		switch args[1] {
		case "view", "diff", "list", "status", "checks":
		default:
			return false
		}
	case "issue":
		switch args[1] {
		case "view", "list", "status":
		default:
			return false
		}
	case "repo":
		switch args[1] {
		case "view", "list":
		default:
			return false
		}
	case "label":
		if args[1] != "list" {
			return false
		}
	case "search":
		switch args[1] {
		case "code", "commits", "issues", "prs", "repos":
		default:
			return false
		}
	case "run", "release", "workflow":
		switch args[1] {
		case "view", "list":
		default:
			return false
		}
	default:
		return false
	}
	isRunList := args[0] == "run" && args[1] == "list"
	valFlags := ghShortValueFlags(args[0], args[1])
	for j := 2; j < len(args); j++ {
		a := args[j]
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "--") {
			flag, _, inline := strings.Cut(a, "=")
			if flag == "--web" || flag == "--output" || flag == "--watch" {
				return false
			}
			// Only advance when a following token exists: trailing flags such as
			// `gh pr list --json` have no subsequent token to mask and list fields.
			if !inline && ghLongValueFlag(args[0], args[1], flag) && j+1 < len(args) {
				j++
			}
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			short, _, _ := strings.Cut(a[1:], "=")
			for k := 0; k < len(short); k++ {
				ch := short[k]
				if (ch == 'w' && !isRunList) || ch == 'o' {
					return false
				}
				// Stop scanning only when a short flag actually takes a value for this subcommand
				// so boolean flags (e.g. `gh run view -e`) cannot skip a following --web/-w/--watch.
				if strings.ContainsRune(valFlags, rune(ch)) {
					if k == len(short)-1 && !strings.ContainsRune(a, '=') {
						if j+1 >= len(args) {
							return false
						}
						j++
					}
					break
				}
			}
		}
	}
	return true
}

func apiRead(args []string) bool {
	endpoint := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			if endpoint || a == "" || strings.HasPrefix(a, "//") || strings.ContainsAny(a, "\\ \r\n") {
				return false
			}
			u, err := url.Parse(a)
			if err != nil || u.User != nil || u.IsAbs() && (u.Scheme != "https" || u.Host != "api.github.com" && u.Host != "github.com") {
				return false
			}
			endpoint = true
			continue
		}
		key, v, inline := strings.Cut(a, "=")
		switch key {
		case "--paginate", "--include", "-i", "--silent", "--slurp":
			if inline {
				return false
			}
			continue
		case "-X", "--method", "--jq", "-q", "--preview", "-p":
		default:
			return false
		}
		if !inline {
			i++
			if i == len(args) {
				return false
			}
			v = args[i]
		}
		if v == "" || strings.HasPrefix(v, "-") {
			return false
		}
		switch key {
		case "-X", "--method":
			if v != "GET" && v != "HEAD" {
				return false
			}
		case "--jq", "-q":
			if !isSafeJqFilterExpr(v) {
				return false
			}
		}
	}
	return endpoint
}
