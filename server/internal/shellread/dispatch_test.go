package shellread

import "testing"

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
	for want, lines := range map[bool][]string{true: {"tool --version", "gh -V", "gh a b c --help", "docker ps -h", "kubectl help get pods", "python3 --help"}, false: {"tool -V", "tool help", "tool help a b", "tool a -h", "tool a --help", "shutdown -h", "halt -h", "reboot --version", "kill -h", "sudo --help", "sh -c id", "env --help", "python3 help run", "node -h", "op --help", "git help checkout", "tool help a b c", "tool --help extra", "ls -h", "sort -h", "df -h"}} {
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
		},
		false: {
			"docker stats", "docker stats --no-stream=false", "docker logs --since", "docker logs --since bad app", "docker logs --tail app", "docker logs --tail -1 app",
			"docker ps --format", "docker ps --format '{{.ID}} {{json .Config.Env}}'", "docker inspect app", "docker inspect --format '{{.Config.Env}}' app",
			"docker inspect --format '{{.Mounts}}' app", "docker inspect --format '{{json .}}' app", "docker inspect --format '{{.Name}}' --format '{{.Env}}' app",
			"kubectl get externalsecrets -o yaml", "kubectl get sealedsecrets -A", "kubectl get vaultsecrets", "kubectl get pods,SealedSecrets", "kubectl get sec/x",
			"kubectl logs app --tail bad", "kubectl logs app --since", "kubectl get pods -n", "kubectl get pods -o", "kubectl get pods -o --raw", "kubectl get pods -o GoTemplateFile=x",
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
	}
	for _, w := range refusedTree {
		if TreeReads(w) {
			t.Errorf("TreeReads(%q) = true, want false", w)
		}
	}
}
