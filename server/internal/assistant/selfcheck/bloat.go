package selfcheck

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// DirectionNoteInput holds one active direction's identifier, display name, and notes text
// for size-only bloat auditing.
type DirectionNoteInput struct {
	id    string
	name  string
	notes string
}

// NewDirectionNoteInput constructs an encapsulated direction note audit input.
func NewDirectionNoteInput(id, name, notes string) DirectionNoteInput {
	return DirectionNoteInput{id: id, name: name, notes: notes}
}

// RepoTarget identifies one bound repository root on a machine.
type RepoTarget struct {
	machine string
	root    string
}

// NewRepoTarget constructs an encapsulated bound repository target.
func NewRepoTarget(machine, root string) RepoTarget {
	return RepoTarget{machine: strings.TrimSpace(machine), root: strings.TrimSpace(root)}
}

// Machine returns the machine identifier for this bound repository target (empty means unresolved).
func (r RepoTarget) Machine() string { return r.machine }

// Root returns the repository root path for this bound repository target.
func (r RepoTarget) Root() string { return r.root }

// RepoFileMeasure holds size-only metrics (never content) for one probed instruction file.
type RepoFileMeasure struct {
	fileName string
	size     int64
	lines    int
}

// NewRepoFileMeasure constructs an encapsulated size-only measurement for one repository instruction file.
func NewRepoFileMeasure(fileName string, size int64, lines int) RepoFileMeasure {
	return RepoFileMeasure{fileName: fileName, size: max(size, 0), lines: max(lines, 0)}
}

// FileName returns the base instruction file name (e.g. AGENTS.md or CLAUDE.md).
func (m RepoFileMeasure) FileName() string { return m.fileName }

// Size returns the UTF-8 byte size.
func (m RepoFileMeasure) Size() int64 { return m.size }

// Lines returns the measured line count (0 when unavailable for oversized/stat-only files).
func (m RepoFileMeasure) Lines() int { return m.lines }

// RepoProbeFunc probes AGENTS.md and CLAUDE.md inside one (machine, repoRoot) and returns
// size-only measurements for existing files plus the count of skipped probes.
// Missing files (not-found) are NOT errors and MUST NOT increment skipped.
type RepoProbeFunc func(ctx context.Context, machine, repoRoot string) (measures []RepoFileMeasure, skipped int)

// MeasureText returns exact UTF-8 byte length and line count without retaining content.
func MeasureText(text string) (int64, int) {
	if len(text) == 0 {
		return 0, 0
	}
	lines := strings.Count(text, "\n")
	if text[len(text)-1] != '\n' {
		lines++
	}
	return int64(len(text)), lines
}

// MeasureBytes returns exact byte length and line count without retaining content.
func MeasureBytes(b []byte) (int64, int) {
	if len(b) == 0 {
		return 0, 0
	}
	lines := bytes.Count(b, []byte{'\n'})
	if b[len(b)-1] != '\n' {
		lines++
	}
	return int64(len(b)), lines
}

// ClassifyBloatSeverity maps a byte size onto ok, warn, or critical using inclusive >= thresholds.
func ClassifyBloatSeverity(size, warnBytes, critBytes int64) assistantwire.SelfCheckBloatSeverity {
	switch {
	case size >= critBytes:
		return assistantwire.SelfCheckBloatCritical
	case size >= warnBytes:
		return assistantwire.SelfCheckBloatWarn
	default:
		return assistantwire.SelfCheckBloatOK
	}
}

// SafeDirectionTarget returns a safe, concise display target for a direction's notes.
func SafeDirectionTarget(id, name string) string {
	cleanName := strings.TrimSpace(textfmt.Clip(textfmt.OneLine(name), 48))
	if cleanName != "" {
		return "direction:" + cleanName
	}
	cleanID := strings.TrimSpace(id)
	if cleanID != "" {
		return "direction." + cleanID + ".notes"
	}
	return "direction.notes"
}

// JoinRepoPath joins a repository root path with a single instruction filename while preserving
// slash style (~/* and POSIX paths use '/', Windows backslash paths use '\').
func JoinRepoPath(repoRoot, fileName string) string {
	root := strings.TrimSpace(repoRoot)
	if root == "" {
		return fileName
	}
	if strings.Contains(root, `\`) && !strings.Contains(root, "/") {
		return strings.TrimRight(root, `\`) + `\` + fileName
	}
	return strings.TrimRight(root, "/") + "/" + fileName
}

// DedupeRepoTargets deduplicates bound repository targets by (canonicalMachine, normalizedRoot),
// sorts them deterministically, and caps the result at maxRepos.
func DedupeRepoTargets(targets []RepoTarget, canonical func(string) string, maxRepos int) []RepoTarget {
	if len(targets) == 0 || maxRepos <= 0 {
		return nil
	}
	type key struct {
		machine string
		root    string
	}
	seen := make(map[key]bool, len(targets))
	out := make([]RepoTarget, 0, min(len(targets), maxRepos))
	for _, t := range targets {
		root := strings.TrimSpace(t.root)
		if root == "" {
			continue
		}
		machine := strings.TrimSpace(t.machine)
		canonMachine := machine
		if canonical != nil && machine != "" {
			canonMachine = canonical(machine)
		}
		normRoot := normalizeRepoRootKey(root)
		if normRoot == "" {
			continue
		}
		k := key{machine: canonMachine, root: normRoot}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, RepoTarget{machine: machine, root: root})
	}
	slices.SortFunc(out, func(a, b RepoTarget) int {
		return cmp.Or(
			strings.Compare(normalizeRepoRootKey(a.root), normalizeRepoRootKey(b.root)),
			strings.Compare(a.machine, b.machine),
		)
	})
	if len(out) > maxRepos {
		out = out[:maxRepos]
	}
	return out
}

func normalizeRepoRootKey(root string) string {
	s := strings.ReplaceAll(strings.TrimSpace(root), `\`, "/")
	s = strings.TrimRight(s, "/")
	return s
}

// SafeRepoLabels computes safe, path-redacted repository labels (<repo_basename>, disambiguated
// on collision by non-sensitive parent or machine label) that never expose full host paths.
func SafeRepoLabels(repos []RepoTarget) []string {
	bases := make([]string, len(repos))
	counts := make(map[string]int, len(repos))
	for i, r := range repos {
		base := repoBaseName(r.root)
		bases[i] = base
		counts[base]++
	}
	labels := make([]string, len(repos))
	used := make(map[string]int, len(repos))
	for i, r := range repos {
		label := bases[i]
		if counts[label] > 1 {
			if r.machine != "" {
				label = r.machine + "/" + label
			} else if parent := safeParentSegment(r.root); parent != "" {
				label = parent + "/" + label
			}
		}
		used[label]++
		labels[i] = label
	}
	// If machine/basename still collides (two repos with same basename on the same machine), add safe parent when distinct.
	for i, r := range repos {
		if used[labels[i]] <= 1 {
			continue
		}
		if parent := safeParentSegment(r.root); parent != "" {
			if r.machine != "" {
				labels[i] = r.machine + "/" + parent + "/" + bases[i]
			} else {
				labels[i] = parent + "/" + bases[i]
			}
		}
	}
	// Guarantee deterministic uniqueness if any labels still collide (e.g. different roots sharing basename and parent,
	// or a literal basename like "app#1" colliding with a generated suffix).
	finalCounts := make(map[string]int, len(labels))
	for _, l := range labels {
		finalCounts[l]++
	}
	occupied := make(map[string]bool, len(labels))
	for l, n := range finalCounts {
		if n == 1 {
			occupied[l] = true
		}
	}
	seenFinal := make(map[string]int, len(labels))
	for i, l := range labels {
		if finalCounts[l] <= 1 {
			continue
		}
		for {
			seenFinal[l]++
			cand := l + "#" + strconv.Itoa(seenFinal[l])
			if !occupied[cand] {
				occupied[cand] = true
				labels[i] = cand
				break
			}
		}
	}
	return labels
}

func repoBaseName(root string) string {
	s := normalizeRepoRootKey(root)
	if s == "" {
		return "repo"
	}
	base := path.Base(s)
	if base == "" || base == "." || base == "/" || base == "~" {
		return "repo"
	}
	return base
}

func safeParentSegment(root string) string {
	s := normalizeRepoRootKey(root)
	dir := path.Dir(s)
	parent := path.Base(dir)
	switch strings.ToLower(parent) {
	case "", ".", "/", "~", "users", "home", "root", "var", "tmp", "opt", "srv":
		return ""
	}
	if strings.HasSuffix(parent, ":") {
		return ""
	}
	// Never leak OS usernames located directly under /Users/<user>, /home/<user>, or C:/Users/<user>.
	grandparent := path.Base(path.Dir(dir))
	switch strings.ToLower(grandparent) {
	case "users", "home":
		return ""
	}
	return parent
}

func hasTraversalSegment(root string) bool {
	return slices.Contains(strings.FieldsFunc(root, func(r rune) bool { return r == '/' || r == '\\' }), "..")
}

// ProbeLocalInstructionFiles inspects AGENTS.md and CLAUDE.md inside a local repository root using
// root-confined os.OpenRoot, regular-file f.Stat() re-checks (preventing symlink escapes and FIFO TOCTOU),
// and bounded io.LimitReader (up to BloatMaxReadBytes). Missing files are ignored; unreadable, escaped,
// or timed-out files increment skipped. File contents are never returned or logged.
func ProbeLocalInstructionFiles(ctx context.Context, repoRoot string) ([]RepoFileMeasure, int) {
	if ctx.Err() != nil {
		return nil, 1
	}
	root := strings.TrimSpace(repoRoot)
	if root == "" {
		return nil, 0
	}
	if hasTraversalSegment(root) {
		return nil, 1
	}
	if strings.HasPrefix(root, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			root = filepath.Join(home, root[2:])
		}
	}
	dirRoot, err := os.OpenRoot(root)
	if err != nil {
		return nil, 1
	}
	defer dirRoot.Close()

	var out []RepoFileMeasure
	skipped := 0
	for _, name := range InstructionFileNames {
		if ctx.Err() != nil {
			skipped++
			break
		}
		info, err := dirRoot.Stat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			skipped++
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		size := info.Size()
		if size <= 0 {
			out = append(out, NewRepoFileMeasure(name, 0, 0))
			continue
		}
		if size > BloatMaxReadBytes {
			out = append(out, NewRepoFileMeasure(name, size, 0))
			continue
		}
		f, err := openRootReadOnlyNoBlock(dirRoot, name)
		if err != nil {
			skipped++
			continue
		}
		opened, statErr := f.Stat()
		if statErr != nil || !opened.Mode().IsRegular() {
			_ = f.Close()
			if statErr != nil {
				skipped++
			}
			continue
		}
		if opened.Size() > BloatMaxReadBytes {
			_ = f.Close()
			out = append(out, NewRepoFileMeasure(name, opened.Size(), 0))
			continue
		}
		buf, readErr := io.ReadAll(io.LimitReader(f, BloatMaxReadBytes+1))
		_ = f.Close()
		if readErr != nil {
			skipped++
			continue
		}
		if int64(len(buf)) > BloatMaxReadBytes {
			out = append(out, NewRepoFileMeasure(name, max(opened.Size(), int64(len(buf))), 0))
			continue
		}
		actualSize, lines := MeasureBytes(buf)
		out = append(out, NewRepoFileMeasure(name, actualSize, lines))
	}
	return out, skipped
}

// AuditInstructionBloat runs the read-only, fail-open size audit across assistant.notes,
// active direction notes, and bound repository root instruction files (AGENTS.md / CLAUDE.md).
// Only size and line metrics are stored; no note or file content ever enters the returned struct.
func AuditInstructionBloat(
	ctx context.Context,
	assistantNotes string,
	directions []DirectionNoteInput,
	repos []RepoTarget,
	directionsUnknown bool,
	probe RepoProbeFunc,
) *assistantwire.SelfCheckInstructionBloat {
	out := &assistantwire.SelfCheckInstructionBloat{
		Unknown: directionsUnknown,
		Items:   []assistantwire.SelfCheckBloatItem{},
	}
	addItem := func(kind assistantwire.SelfCheckBloatKind, target string, size int64, lines int, warnBytes, critBytes int64) {
		sev := ClassifyBloatSeverity(size, warnBytes, critBytes)
		out.Items = append(out.Items, assistantwire.SelfCheckBloatItem{
			Kind:          kind,
			Target:        target,
			Bytes:         size,
			Lines:         lines,
			WarnBytes:     warnBytes,
			CriticalBytes: critBytes,
			Severity:      sev,
		})
		switch sev {
		case assistantwire.SelfCheckBloatCritical:
			out.CriticalCount++
		case assistantwire.SelfCheckBloatWarn:
			out.WarnCount++
		}
	}

	if assistantNotes != "" {
		size, lines := MeasureText(assistantNotes)
		addItem(
			assistantwire.SelfCheckBloatAssistantNotes,
			"assistant.notes",
			size,
			lines,
			AssistantNotesWarnBytes,
			AssistantNotesCriticalBytes,
		)
	}

	for _, d := range directions {
		if d.notes == "" {
			continue
		}
		size, lines := MeasureText(d.notes)
		addItem(
			assistantwire.SelfCheckBloatDirectionNotes,
			SafeDirectionTarget(d.id, d.name),
			size,
			lines,
			DirectionNotesWarnBytes,
			DirectionNotesCriticalBytes,
		)
	}

	if len(repos) > 0 && probe != nil {
		labels := SafeRepoLabels(repos)
		pctx, cancel := context.WithTimeout(ctx, BloatRepoProbeTimeout)
		defer cancel()
		for i, repo := range repos {
			if pctx.Err() != nil {
				out.RepoFilesSkipped += len(repos) - i
				break
			}
			measures, skipped := probe(pctx, repo.machine, repo.root)
			out.RepoFilesSkipped += skipped
			for _, m := range measures {
				out.RepoFilesChecked++
				addItem(
					assistantwire.SelfCheckBloatRepoInstruction,
					labels[i]+"/"+m.fileName,
					m.size,
					m.lines,
					RepoInstructionWarnBytes,
					RepoInstructionCriticalBytes,
				)
			}
		}
	}

	SortBloatItems(out.Items)
	return out
}

// SortBloatItems sorts audited bloat items deterministically:
// severity desc (critical > warn > ok), then bytes desc, then target asc, then kind asc.
func SortBloatItems(items []assistantwire.SelfCheckBloatItem) {
	slices.SortFunc(items, func(a, b assistantwire.SelfCheckBloatItem) int {
		return cmp.Or(
			cmp.Compare(bloatSeverityRank(b.Severity), bloatSeverityRank(a.Severity)),
			cmp.Compare(b.Bytes, a.Bytes),
			strings.Compare(a.Target, b.Target),
			strings.Compare(string(a.Kind), string(b.Kind)),
		)
	})
}

func bloatSeverityRank(s assistantwire.SelfCheckBloatSeverity) int {
	switch s {
	case assistantwire.SelfCheckBloatCritical:
		return 2
	case assistantwire.SelfCheckBloatWarn:
		return 1
	default:
		return 0
	}
}

// MemoryFileInput holds one read-only memory directory entry for MEMORY.md watermark and orphan auditing.
// File contents are inspected purely in memory to compute byte size, line count, and markdown index references;
// contents are never returned, logged, or mutated, and no files are ever modified or deleted.
type MemoryFileInput struct {
	name    string
	content string
}

// NewMemoryFileInput constructs an encapsulated read-only memory file audit input.
func NewMemoryFileInput(name, content string) MemoryFileInput {
	return MemoryFileInput{name: strings.TrimSpace(name), content: content}
}

// MemoryAuditResult captures size-only and orphan-count metrics for the assistant's memory directory.
type MemoryAuditResult struct {
	HasIndex    bool
	IndexBytes  int64
	IndexLines  int
	CapBytes    int64
	Percent     int
	Severity    assistantwire.SelfCheckBloatSeverity
	TotalFiles  int
	OrphanFiles int
}

// NewMemoryAuditFromMetrics constructs a MemoryAuditResult from read-only size/count metrics
// returned by the node's read-only memory audit op (zero file content crosses the wire).
func NewMemoryAuditFromMetrics(hasIndex bool, indexBytes int64, indexLines, totalFiles, orphanFiles int) MemoryAuditResult {
	res := MemoryAuditResult{
		HasIndex:    hasIndex,
		IndexBytes:  max(indexBytes, 0),
		IndexLines:  max(indexLines, 0),
		CapBytes:    MemoryIndexHardCapBytes,
		Severity:    assistantwire.SelfCheckBloatOK,
		TotalFiles:  max(totalFiles, 0),
		OrphanFiles: max(orphanFiles, 0),
	}
	if res.HasIndex && res.CapBytes > 0 {
		res.Percent = int((res.IndexBytes * 100) / res.CapBytes)
		res.Severity = ClassifyBloatSeverity(res.IndexBytes, MemoryIndexWarnBytes, MemoryIndexCriticalBytes)
	}
	return res
}

// AuditMemoryDirectory performs a pure, read-only audit of the assistant's memory files:
//   - Measures memory/MEMORY.md against the 24 KiB hard truncation cap (warn >= 75% / 18 KiB, critical >= 100% / 24 KiB).
//   - Counts ordinary .md note files (excluding MEMORY.md and memory-merge.md) that are not linked from MEMORY.md.
//
// It never mutates or deletes files and never returns file contents or names.
func AuditMemoryDirectory(files []MemoryFileInput) MemoryAuditResult {
	res := MemoryAuditResult{
		CapBytes: MemoryIndexHardCapBytes,
		Severity: assistantwire.SelfCheckBloatOK,
	}
	var indexContent string
	seenNotes := make(map[string]bool, len(files))
	noteNames := make([]string, 0, len(files))
	for _, f := range files {
		name := strings.TrimSpace(f.name)
		if name == "" {
			continue
		}
		if name == MemoryIndexFileName {
			res.HasIndex = true
			indexContent = f.content
			res.IndexBytes, res.IndexLines = MeasureText(f.content)
			continue
		}
		if name == MemoryMergeReportFileName || !strings.HasSuffix(strings.ToLower(name), ".md") {
			continue
		}
		if seenNotes[name] {
			continue
		}
		seenNotes[name] = true
		noteNames = append(noteNames, name)
	}
	res.TotalFiles = len(noteNames)
	if res.HasIndex && res.CapBytes > 0 {
		res.Percent = int((res.IndexBytes * 100) / res.CapBytes)
		res.Severity = ClassifyBloatSeverity(res.IndexBytes, MemoryIndexWarnBytes, MemoryIndexCriticalBytes)
	}
	for _, name := range noteNames {
		if !res.HasIndex || !memoryIndexReferencesFile(indexContent, name) {
			res.OrphanFiles++
		}
	}
	return res
}

// ProbeLocalMemoryDir performs a read-only, root-confined audit of a local memory directory
// (MEMORY.md size/watermark + orphan .md file count). It never creates, edits, or removes files.
func ProbeLocalMemoryDir(ctx context.Context, memoryDir string) (MemoryAuditResult, bool) {
	if ctx.Err() != nil {
		return MemoryAuditResult{}, false
	}
	root := strings.TrimSpace(memoryDir)
	if root == "" || hasTraversalSegment(root) {
		return MemoryAuditResult{}, false
	}
	if strings.HasPrefix(root, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			root = filepath.Join(home, root[2:])
		}
	}
	dirRoot, err := os.OpenRoot(root)
	if err != nil {
		return MemoryAuditResult{}, false
	}
	defer dirRoot.Close()

	entries, err := fs.ReadDir(dirRoot.FS(), ".")
	if err != nil {
		return MemoryAuditResult{}, false
	}
	var inputs []MemoryFileInput
	var oversizedIndexBytes int64
	for _, ent := range entries {
		if ctx.Err() != nil {
			return MemoryAuditResult{}, false
		}
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(strings.ToLower(name), ".md") {
			continue
		}
		info, err := dirRoot.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if name != MemoryIndexFileName {
			// Only MEMORY.md content is needed to parse markdown links; other .md files are never read.
			inputs = append(inputs, NewMemoryFileInput(name, ""))
			continue
		}
		if info.Size() > BloatMaxReadBytes {
			// Oversized MEMORY.md: record stat size without reading huge content into memory.
			oversizedIndexBytes = info.Size()
			continue
		}
		f, err := openRootReadOnlyNoBlock(dirRoot, name)
		if err != nil {
			return MemoryAuditResult{}, false
		}
		opened, statErr := f.Stat()
		if statErr != nil || !opened.Mode().IsRegular() {
			_ = f.Close()
			continue
		}
		if opened.Size() > BloatMaxReadBytes {
			_ = f.Close()
			oversizedIndexBytes = opened.Size()
			continue
		}
		buf, readErr := io.ReadAll(io.LimitReader(f, BloatMaxReadBytes+1))
		_ = f.Close()
		if readErr != nil {
			return MemoryAuditResult{}, false
		}
		if int64(len(buf)) > BloatMaxReadBytes {
			oversizedIndexBytes = max(opened.Size(), int64(len(buf)))
			continue
		}
		inputs = append(inputs, NewMemoryFileInput(name, string(buf)))
	}
	res := AuditMemoryDirectory(inputs)
	if oversizedIndexBytes > 0 {
		res.HasIndex = true
		res.IndexBytes = oversizedIndexBytes
		res.IndexLines = 0
		res.Percent = int((res.IndexBytes * 100) / res.CapBytes)
		res.Severity = ClassifyBloatSeverity(res.IndexBytes, MemoryIndexWarnBytes, MemoryIndexCriticalBytes)
		// Could not parse oversized MEMORY.md links; do not falsely report all notes as orphans.
		res.OrphanFiles = 0
	}
	return res, true
}

// ApplyMemoryAudit merges read-only memory/MEMORY.md watermark and orphan .md counts into a
// SelfCheckInstructionBloat report without ever modifying files or flipping Actionable().
func ApplyMemoryAudit(out *assistantwire.SelfCheckInstructionBloat, audit MemoryAuditResult, skipped bool) {
	if out == nil {
		return
	}
	if skipped {
		out.MemoryAuditSkipped = true
		return
	}
	if !audit.HasIndex && audit.TotalFiles == 0 {
		return
	}
	out.MemoryIndexCapBytes = audit.CapBytes
	out.MemoryTotalFiles = audit.TotalFiles
	out.MemoryOrphanFiles = audit.OrphanFiles
	if !audit.HasIndex {
		return
	}
	out.MemoryIndexBytes = audit.IndexBytes
	out.MemoryIndexPercent = audit.Percent
	sev := ClassifyBloatSeverity(audit.IndexBytes, MemoryIndexWarnBytes, MemoryIndexCriticalBytes)
	out.Items = append(out.Items, assistantwire.SelfCheckBloatItem{
		Kind:          assistantwire.SelfCheckBloatMemoryIndex,
		Target:        "memory/" + MemoryIndexFileName,
		Bytes:         audit.IndexBytes,
		Lines:         audit.IndexLines,
		WarnBytes:     MemoryIndexWarnBytes,
		CriticalBytes: MemoryIndexCriticalBytes,
		Severity:      sev,
	})
	switch sev {
	case assistantwire.SelfCheckBloatCritical:
		out.CriticalCount++
	case assistantwire.SelfCheckBloatWarn:
		out.WarnCount++
	}
	SortBloatItems(out.Items)
}

// memoryIndexReferencesFile matches markdown links ](name) in MEMORY.md using the same target
// normalization as node/memory_merge.go (stripping <...>, ./, and optional markdown link titles).
func memoryIndexReferencesFile(indexContent, name string) bool {
	for _, line := range strings.Split(indexContent, "\n") {
		if memoryIndexLineLinks(line, name) {
			return true
		}
	}
	return false
}

func memoryIndexLineLinks(line, name string) bool {
	for rest := line; ; {
		i := strings.Index(rest, "](")
		if i < 0 {
			return false
		}
		escapeStart := i
		for escapeStart > 0 && rest[escapeStart-1] == '\\' {
			escapeStart--
		}
		rest = rest[i+2:]
		if (i-escapeStart)%2 != 0 {
			continue
		}
		end := strings.IndexByte(rest, ')')
		if end < 0 {
			return false
		}
		target, _, _ := strings.Cut(strings.TrimSpace(rest[:end]), " ")
		target = strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(target, "<"), ">"), "./")
		if target == name {
			return true
		}
		rest = rest[end+1:]
	}
}
