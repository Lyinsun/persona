package shellread

import (
	"strings"
	"testing"
)

func TestStaticDispatch(t *testing.T) {
	for _, s := range []string{"./tool --help", "/tmp/x --help", "~/bin/run --version", "tool --help > out", "tool --help $(touch x)", "tool $FLAGS", "cat x &", "(ls)", "while true;do ls;done", "LANG=x bash -c 'echo hi' > out", "PATH=x cat x", "f(){ ls; }", "tool <input"} {
		if Static(s) {
			t.Errorf("accepted %q", s)
		}
	}
	for _, s := range []string{"LANG=C LC_ALL=C NO_COLOR=1 tool help status", "TZ=UTC CLICOLOR=0 grep x | head -n 1"} {
		if !Static(s) {
			t.Errorf("rejected %q", s)
		}
	}
}
func TestMetadataShapes(t *testing.T) {
	for want, lines := range map[bool][]string{
		true: {
			"tool --version", "gh -V", "gh a b c --help", "docker ps -h", "kubectl help get pods", "python3 --help",
			"go version", "helm version", "terraform version", "gh version", "cargo version", "gcloud version",
		},
		false: {
			"tool -V", "tool help", "tool help a b", "tool a -h", "tool a --help", "shutdown -h", "halt -h", "reboot --version",
			"kill -h", "sudo --help", "sh -c id", "env --help", "python3 help run", "node -h", "op --help", "git help checkout",
			"tool help a b c", "tool --help extra", "ls -h", "sort -h", "df -h",
			"go version /bin/ls", "go version -m /bin/ls", "helm version --kubeconfig /tmp/prod",
			"npm version", "npm version patch", "tool version", "aws version", "brew version",
		},
	} {
		for _, line := range lines {
			w, ok := SplitStatic(line)
			if !ok || MetadataQuery(w[0]) != want {
				t.Errorf("%s want %t", line, want)
			}
		}
	}
}

func TestStaticHomeExpansion(t *testing.T) {
	for _, line := range []string{"echo ~root", "gh api ~/.ssh/id_rsa", "cat ~", "LANG=~root cat f"} {
		if Static(line) {
			t.Errorf("accepted %s", line)
		}
	}
	for _, line := range []string{"echo '~root'", "echo \"~root\"", "echo \\~root", "git diff HEAD~1"} {
		if !Static(line) {
			t.Errorf("rejected %s", line)
		}
	}
	if !Command("echo ~root") {
		t.Error("permission card grammar unexpectedly changed")
	}
}

func TestContainerAndKubeOptions(t *testing.T) {
	for want, lines := range map[bool][]string{
		true: {
			"docker stats --no-stream", "docker logs --since 10m --tail=20 app", "docker logs --since=2025-01-01T12:00:00Z app",
			"docker ps --format '{{.ID}} | {{.Names}}'", "docker inspect --format '{{.State.Status}}' app", "docker inspect --format='{{.Name}}' app",
			"kubectl get pods -n demo -o wide", "kubectl logs app --since=5m --tail 10", "kubectl get pods,services -A",
			"kubectl -n demo get pods", "kubectl -n=demo get pods -o wide",
			"kubectl --namespace prod logs app --tail 20", "kubectl --namespace=kube-system describe pod coredns",
		},
		false: {
			"docker stats", "docker stats --no-stream=false", "docker logs --since", "docker logs --since bad app", "docker logs --tail app", "docker logs --tail -1 app",
			"docker ps --format", "docker ps --format '{{.ID}} {{json .Config.Env}}'", "docker inspect app", "docker inspect --format '{{.Config.Env}}' app",
			"docker inspect --format '{{.Mounts}}' app", "docker inspect --format '{{json .}}' app", "docker inspect --format '{{.Name}}' --format '{{.Env}}' app",
			"kubectl get externalsecrets -o yaml", "kubectl get sealedsecrets -A", "kubectl get vaultsecrets", "kubectl get pods,SealedSecrets", "kubectl get sec/x",
			"kubectl logs app --tail bad", "kubectl logs app --since", "kubectl get pods -n", "kubectl get pods -o", "kubectl get pods -o --raw", "kubectl get pods -o GoTemplateFile=x",
			"kubectl -n demo get secrets", "kubectl -n secret get pods", "kubectl -n sec get pods", "kubectl -n ../etc get pods",
			"kubectl -n demo delete pod x", "kubectl -n -A get pods", "kubectl -A get pods",
			"kubectl --kubeconfig /tmp/prod get pods", "kubectl -n demo", "kubectl -n get pods", "kubectl -- get pods",
			"kubectl --namespace= get pods",
		},
	} {
		for _, line := range lines {
			w, ok := SplitStatic(line)
			if !ok || (ContainerQuery(w[0]) || KubeQuery(w[0])) != want {
				t.Errorf("%q want %t", line, want)
			}
		}
	}
}

func TestStreamFilterAndTreeReadsReadOnlyForms(t *testing.T) {
	allowedFilters := [][]string{
		{"cat", "-n"},
		{"cat", "-b", "-s"},
		{"cat", "--number"},
		{"wc", "-l", "-w"},
		{"wc", "-L"},
		{"wc", "--lines", "--words"},
		{"head", "-c", "100"},
		{"head", "-c100"},
		{"head", "--lines=10"},
		{"head", "-q", "-n", "5"},
		{"tail", "-n", "+2"},
		{"tail", "-n+2"},
		{"tail", "--lines=+2"},
		{"tail", "-c", "64"},
		{"tail", "--quiet", "-n", "10"},
		{"grep", "-o", "foo"},
		{"grep", "-h", "-x", "foo"},
		{"grep", "-C", "3", "func"},
		{"grep", "-A2", "-B1", "-m5", "err"},
		{"grep", "-e", "foo", "-e", "bar"},
		{"grep", "--regexp=foo"},
		{"grep", "--ignore-case", "--only-matching", "foo"},
		{"grep", "--max-count=5", "--context=2", "foo"},
		{"grep", "--", "-foo"},
		{"rg", "-o", "-C", "2", "needle"},
		{"sed", "s/foo/bar/g"},
		{"sed", "-E", "s/a/b/g"},
		{"sed", "-n", "/pattern/p"},
		{"sed", "-n", "/start/,/end/p"},
		{"sed", "/^#/d"},
		{"sed", "-n", "10,+20p"},
		{"sed", "-n", "/keep/!d"},
		{"sed", "s/foo/bar/g; s/baz/qux/g"},
		{"sed", "-n", "/foo/{p;q;}"},
		{"sed", "-e", "1,5p", "-e", "10,15p"},
		{"sed", "y/abc/ABC/"},
		{"sed", "-n", "/foo/="},
		{"sed", "-u", "s/[a/b]/x/g"},
		{"awk", "-F:", "{print $1}"},
		{"awk", "-F", ",", "{print $1, $2}"},
		{"awk", "{print $NF}"},
		{"awk", "{print NR, $0}"},
		{"awk", "NR==1 {print $1}"},
		{"awk", "NR>1 {print $2, $NF}"},
	}
	for _, w := range allowedFilters {
		if !StreamFilter(w) {
			t.Errorf("StreamFilter(%q) = false, want true", w)
		}
	}

	refusedFilters := [][]string{
		{"cat", "file.txt"},
		{"cat", "-n", "file.txt"},
		{"wc", "--files0-from=list"},
		{"wc", "-l", "file.txt"},
		{"head", "-n", "5", "file.txt"},
		{"head", "-n", "+2"},
		{"tail", "-f"},
		{"tail", "-F"},
		{"tail", "--follow"},
		{"tail", "-n", "5", "file.txt"},
		{"grep", "-f", "pats.txt"},
		{"grep", "-r", "foo"},
		{"grep", "foo", "file.txt"},
		{"grep", "-e", "foo", "file.txt"},
		{"rg", "--pre=sh", "foo"},
		{"sed", "-i", "s/a/b/"},
		{"sed", "-f", "script.sed"},
		{"sed", "s/a/b/e"},
		{"sed", "s/a/b/w out.txt"},
		{"sed", "s/[a/b]/x/e"},
		{"sed", "s/[a\\]/x/e"},
		{"sed", "/foo/r /etc/passwd"},
		{"sed", "1p", "file.txt"},
		{"sed", "-e", "1p", "file.txt"},
		{"awk", "-f", "script.awk"},
		{"awk", "-v", "x=1", "{print $1}"},
		{"awk", "-F:", "{print $1}", "file.txt"},
		{"awk", "{system(\"id\")}"},
		{"awk", "{print $1 > \"out\"}"},
		{"awk", "{print ENVIRON[\"HOME\"]}"},
	}
	for _, w := range refusedFilters {
		if StreamFilter(w) {
			t.Errorf("StreamFilter(%q) = true, want false", w)
		}
	}

	allowedTree := [][]string{
		{"tree", "-L", "2", "-I", "node_modules", "--dirsfirst"},
		{"tree", "-L2", "-P", "*.go", "--noreport", "--gitignore", "--prune", "--si", "--du"},
		{"tree", "--", "src"},
		{"tree", "-dL", "2"},
		{"tree", "-aL", "2", "src"},
		{"tree", "-adL", "3", "src"},
		{"tree", "-aI", "node_modules", "src"},
		{"tree", "-dP", "*.go", "src"},
		{"tree", "-aL", "2", "-dI", "node_modules|.git", "src"},
	}
	for _, w := range allowedTree {
		if !TreeReads(w) {
			t.Errorf("TreeReads(%q) = false, want true", w)
		}
	}
	refusedTree := [][]string{
		{"tree", "-o", "out.txt"},
		{"tree", "--output", "out.txt"},
		{"tree", "-R"},
		{"tree", "-l"},
		{"tree", "-I"},
		{"tree", "-P"},
		{"tree", "-dL"},
		{"tree", "-dL", "abc"},
		{"tree", "-aI"},
		{"tree", "-aI", "-o", "out.txt"},
		{"tree", "-Ifoo"},
		{"tree", "-Pfoo"},
		{"tree", "-dLo", "out.txt"},
		{"tree", "-lL", "2"},
		{"tree", "-RL", "2"},
		{"tree", "-oL", "2"},
	}
	for _, w := range refusedTree {
		if TreeReads(w) {
			t.Errorf("TreeReads(%q) = true, want false", w)
		}
	}
}

func TestLsofQueryAndFdReadsFalsePositives(t *testing.T) {
	allowedLsof := [][]string{
		{"lsof", "-i", ":8080"},
		{"lsof", "-ti:8080"},
		{"lsof", "-ti", ":8080"},
		{"lsof", "-t", "-i", ":8080"},
		{"lsof", "-nP", "-i", "TCP:8080", "-s", "TCP:LISTEN"},
		{"lsof", "-nP", "-i4TCP:8080", "-sTCP:ESTABLISHED"},
		{"lsof", "-i6UDP:53"},
		{"lsof", "-i", "tcp:8000-8080"},
		{"lsof", "-a", "-p", "1234,5678", "-i", "TCP"},
		{"lsof", "-p1234,5678"},
		{"lsof", "-nPiU"},
		{"lsof", "-i", "-P"},
	}
	for _, w := range allowedLsof {
		if !LsofQuery(w) {
			t.Errorf("LsofQuery(%q) = false, want true", w)
		}
	}

	refusedLsof := [][]string{
		{"lsof", "-r"},
		{"lsof", "/etc/passwd"},
		{"lsof", "-i", "/etc/passwd"},
		{"lsof", "-i", "@example.com:80"},
		{"lsof", "-i", ":"},
		{"lsof", "-i", "TCP:"},
		{"lsof", "-p"},
		{"lsof", "-p", "1234,"},
		{"lsof", "-s"},
		{"lsof", "-s", "UDP:LISTEN"},
		{"lsof", "+D", "/etc"},
		{"lsof", "-c", "ssh"},
		{"lsof", "-u", "root"},
	}
	for _, w := range refusedLsof {
		if LsofQuery(w) {
			t.Errorf("LsofQuery(%q) = true, want false", w)
		}
	}

	allowedFd := [][]string{
		{"--no-hidden", "--no-follow", "--no-ignore-dot", "--no-ignore-global", "--no-require-git", "."},
		{"--changed-after", "1d", "--and", "test", "src"},
		{"--changed-after=2h", "--and=go$"},
	}
	for _, args := range allowedFd {
		if !FdReads(args) {
			t.Errorf("FdReads(%q) = false, want true", args)
		}
	}

	refusedFd := [][]string{
		{"--no-hidden=true"},
		{"--changed-after"},
		{"--and"},
		{"--and="},
		{"--exec", "rm"},
	}
	for _, args := range refusedFd {
		if FdReads(args) {
			t.Errorf("FdReads(%q) = true, want false", args)
		}
	}

	for _, cmd := range []string{
		"lsof -ti :8080",
		"lsof -nP -i TCP:8080 -s TCP:LISTEN",
		"fd --no-ignore-dot --changed-after 1d --and test src",
	} {
		if !Command(cmd) {
			t.Errorf("Command(%q) = false, want true", cmd)
		}
	}
}

func TestProcessAndContainerQueryFalsePositives(t *testing.T) {
	allowedPs := [][]string{
		{"ps", "-eo", "pid,comm"},
		{"ps", "-eo", "pid,ppid,%cpu,%mem,args", "--no-headers"},
		{"ps", "-eopid,comm"},
		{"ps", "-ao", "pid,comm"},
		{"ps", "-axo", "pid,command"},
		{"ps", "-ax"},
		{"ps", "-fp", "1234"},
		{"ps", "-fp1234,5678"},
		{"ps", "-efww"},
		{"ps", "-ww", "-p", "1234"},
		{"ps", "auxw"},
		{"ps", "auxww"},
		{"ps", "axw"},
		{"ps", "axww"},
		{"ps", "axo", "pid,command"},
		{"ps", "axwo", "pid,ppid,comm"},
		{"ps", "--pid", "1234,5678"},
		{"ps", "--pid=1234"},
		{"ps", "--format", "pid,comm"},
		{"ps", "--format=pid,ppid,args"},
		{"ps", "-o", "pid comm"},
	}
	for _, w := range allowedPs {
		if !ProcessQuery(w) {
			t.Errorf("ProcessQuery(%q) = false, want true", w)
		}
	}

	refusedPs := [][]string{
		{"ps", "e"},
		{"ps", "eww"},
		{"ps", "auxe"},
		{"ps", "axe"},
		{"ps", "aex"},
		{"ps", "axeo", "pid,comm"},
		{"ps", "-E"},
		{"ps", "-eE"},
		{"ps", "-fE"},
		{"ps", "-eo"},
		{"ps", "-eo", "-p"},
		{"ps", "-eo", "   "},
		{"ps", "-fp"},
		{"ps", "-fp", "abc"},
		{"ps", "axo"},
		{"ps", "axo", "-p"},
		{"ps", "--pid"},
		{"ps", "--pid="},
		{"ps", "--pid=abc"},
		{"ps", "--format"},
		{"ps", "--format="},
		{"ps", "--format=-p"},
		{"ps", "--no-headers=true"},
		{"ps", "-Z"},
	}
	for _, w := range refusedPs {
		if ProcessQuery(w) {
			t.Errorf("ProcessQuery(%q) = true, want false", w)
		}
	}

	allowedDocker := [][]string{
		{"docker", "ps", "-aq"},
		{"docker", "ps", "-qa"},
		{"docker", "images", "-aq"},
		{"docker", "stats", "--no-stream", "-aq"},
		{"docker", "logs", "-n", "50", "app"},
		{"docker", "logs", "-n=50", "app"},
		{"docker", "logs", "-n50", "app"},
		{"docker", "logs", "-t", "--tail", "20", "app"},
		{"docker", "logs", "--timestamps", "-n", "10", "app"},
		{"docker", "compose", "ps", "-a"},
		{"docker", "compose", "ps", "-q"},
		{"docker", "compose", "ps", "-aq"},
		{"docker", "compose", "ps", "--all", "--quiet"},
	}
	for _, w := range allowedDocker {
		if !ContainerQuery(w) {
			t.Errorf("ContainerQuery(%q) = false, want true", w)
		}
	}

	refusedDocker := [][]string{
		{"docker", "logs", "-f", "app"},
		{"docker", "logs", "-ft", "app"},
		{"docker", "logs", "-n", "bad", "app"},
		{"docker", "logs", "-n", "app"},
		{"docker", "logs", "-n50", "-f", "app"},
		{"docker", "logs", "--timestamps=true", "app"},
		{"docker", "logs", "-aq", "app"},
		{"docker", "stats", "-aq"},
		{"docker", "compose", "ps", "--format", "{{json .}}"},
		{"docker", "compose", "exec", "app", "sh"},
	}
	for _, w := range refusedDocker {
		if ContainerQuery(w) {
			t.Errorf("ContainerQuery(%q) = true, want false", w)
		}
	}

	for _, cmd := range []string{
		"ps -eo pid,comm --no-headers",
		"ps axo pid,command",
		"docker ps -aq",
		"docker logs -t -n 50 app",
		"docker compose ps -aq",
	} {
		if !Command(cmd) {
			t.Errorf("Command(%q) = false, want true", cmd)
		}
	}
}

func TestStreamFilterRipgrepAndGrepFlagsFalsePositives(t *testing.T) {
	allowed := [][]string{
		{"rg", "-S", "needle"},
		{"rg", "--smart-case", "needle"},
		{"rg", "-N", "needle"},
		{"rg", "--no-line-number", "needle"},
		{"rg", "-I", "-H", "needle"},
		{"rg", "-P", "foo(?=bar)"},
		{"rg", "--pcre2", "foo(?=bar)"},
		{"rg", "-a", "needle"},
		{"rg", "--text", "needle"},
		{"rg", "-U", "foo\\nbar"},
		{"rg", "--multiline", "foo\\nbar"},
		{"rg", "--no-heading", "--trim", "--column", "needle"},
		{"rg", "--json", "--count-matches", "needle"},
		{"rg", "--color", "never", "needle"},
		{"rg", "--color", "ansi", "needle"},
		{"rg", "--color=always", "needle"},
		{"rg", "-SN", "-C", "2", "needle"},
		{"grep", "-a", "needle"},
		{"grep", "--text", "needle"},
		{"grep", "-P", "foo(?=bar)"},
		{"grep", "--perl-regexp", "foo(?=bar)"},
		{"grep", "-H", "needle"},
		{"grep", "--color=always", "needle"},
	}
	for _, w := range allowed {
		if !StreamFilter(w) {
			t.Errorf("StreamFilter(%q) = false, want true", w)
		}
	}

	refused := [][]string{
		{"rg", "-E", "utf-8", "needle"},
		{"rg", "-h", "needle"},
		{"rg", "-L", "needle"},
		{"rg", "-f", "pats.txt"},
		{"rg", "--pre=sh", "needle"},
		{"rg", "--color", "invalid", "needle"},
		{"rg", "--color", "never", "needle", "file.txt"},
		{"rg", "--color"},
		{"grep", "--color", "never", "needle"},
		{"grep", "-S", "needle"},
		{"grep", "-N", "needle"},
		{"grep", "-a", "needle", "file.txt"},
	}
	for _, w := range refused {
		if StreamFilter(w) {
			t.Errorf("StreamFilter(%q) = true, want false", w)
		}
	}
}

func TestReadOnlyCommandLookup(t *testing.T) {
	for want, commands := range map[bool][]string{
		true: {
			`command -V ol`,
			`command -p -v ol`,
			`command -pv ol`,
			`command -pV ol`,
			`command -vp ol`,
			`command -v -p ol`,
			`command -v -- ol`,
			`command -pv op`,
			`command -p -v op`,
			`command -pv lark-cli`,
		},
		false: {
			`command -p op read op://vault/item/field`,
			`command -x -v op`,
			`command -p ol POST /messages '{"text":"hi"}'`,
			`command -p ol --help`,
			`command -- -v ol`,
		},
	} {
		for _, cmd := range commands {
			if got := CommandLookup(strings.Fields(cmd)); got != want {
				t.Errorf("%q: lookup = %v, want %v", cmd, got, want)
			}
		}
	}
}
