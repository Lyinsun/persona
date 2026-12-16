package kb

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"
)

// Tier-quota interleaved search for the kb_search tool.
//
// The knowledge base holds two source layers:
//
//   - layerOriginal (primary records): chat message days, mail/message originals, meeting transcripts and minutes
//     originals, document originals and notes, plus the per-source profile pages and the ExtraDirs note files.
//   - layerDerived (curation pages): the distilled pages the knowledge curation writes from those records for
//     projects and topics — projects/<id>/summary.md, projects/<id>/log.md and topics/<slug>/summary.md.
//
// A plain line cap let the high-volume derived pages, which SearchRanked scans first by file tier, fill the cap
// before original records were scanned; a blanket original-first reversal would instead let chat volume starve the
// derived pages. The tiered search therefore collects candidates per layer with independent caps, allocates the
// limit between the layers (the derived share is at most a quarter of the limit with a floor of two when the layer
// has hits and limit >= 2), backfills an unused quota to the other layer, labels every hit with its layer, and
// relaxes the all-words same-line match to an any-word match — ordered by matched-word count then recency — when a
// multi-word AND search returns nothing. The index, the topic generation and the tool name are untouched.
//
// The result types stay unexported in this package (the kb domain ratchet counts exported records and named
// primitives); the assistant root reaches the feature through SearchTieredText, which returns the rendered tool
// output, and through FormatSearchHits for the kind-filtered path.

// Source layers for a search hit. They are untyped constants rather than a named int type: the kb domain ratchet
// counts named primitive type declarations against a baseline that only shrinks.
const (
	// layerOriginal is a primary record or a per-source page (chat days, transcripts, docs, notes, …).
	layerOriginal = 0
	// layerDerived is a curated project/topic summary or log page distilled from primary records.
	layerDerived = 1

	fallbackNone      = 0
	fallbackProximity = 1
	fallbackRelaxedOR = 2
)

// searchLayerTag is the stable, English, model-facing label rendered before each hit line.
func searchLayerTag(layer int) string {
	if layer == layerDerived {
		return "[derived]"
	}
	return "[original]"
}

// tieredHit is a line hit carrying its source layer and the match metadata the relaxed ordering uses.
type tieredHit struct {
	Hit
	Layer      int
	WordHits   int
	WindowHits int
	Recency    time.Time
}

// searchReport is the result of searchTiered; FormatSearchReport renders it for the kb_search tool.
type searchReport struct {
	Query            string
	Words            []string
	Hits             []tieredHit
	Fallback         bool
	FallbackMode     int
	SkippedExtraDirs int
}

// searchLayerOf classifies a slash-form path relative to the data dir (or an absolute ExtraDir path) into the
// original or derived layer. Only the curation's distilled project/topic pages are derived; every other searched
// file is a primary record or a per-source profile.
func searchLayerOf(rel string) int {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) == 3 && (parts[0] == KindProject || parts[0] == KindTopic) {
		if parts[2] == "summary.md" || parts[2] == "log.md" {
			return layerDerived
		}
	}
	return layerOriginal
}

// hasAny reports whether lowered text contains at least one of the folded query words (the relaxed OR gate).
func hasAny(lowered string, ws []string) bool {
	for _, w := range ws {
		if strings.Contains(lowered, w) {
			return true
		}
	}
	return false
}

// orLineMatcher matches a line containing any query word (case- and normalization-insensitive, like matcher).
func orLineMatcher(ws []string) func(string) bool {
	return func(l string) bool {
		return hasAny(fold(l), ws)
	}
}

// countWordHits counts the distinct query words found in a folded line.
func countWordHits(foldedLine string, ws []string) int {
	n := 0
	for _, w := range ws {
		if strings.Contains(foldedLine, w) {
			n++
		}
	}
	return n
}

// hitRecency is the recency signal for the relaxed ordering: a chat day file's own date when the path is a chat
// messages day, otherwise the file's modification time. It returns the zero time when neither is available.
func hitRecency(rel, path string) time.Time {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) == 4 && parts[0] == KindChat && parts[2] == "messages" {
		if d, err := time.Parse("2006-01-02", strings.TrimSuffix(parts[3], ".md")); err == nil {
			return d
		}
	}
	if st := statFile(path); st.ok {
		return time.Unix(0, st.mod)
	}
	return time.Time{}
}

func lineSkipped(l string, skips []func(line string) bool) bool {
	for _, f := range skips {
		if f(l) {
			return true
		}
	}
	return false
}

// collectTiered scans the same files SearchRankedFiltered scans, in the same order, and collects matching lines
// tagged with their layer. match is the per-line predicate (nil when proximityMode is true) and fileKeeps the cheap
// whole-file gate (hasAll for AND/proximity, hasAny for OR). When filter is non-nil (from the persistent .search/
// index), candidate files inside the data dir are pruned in parallel before being read; missing, stale or broken
// indexes fall back safely to scanning directly. Each layer keeps at most perLayerCap hits in scan order, so a flood
// in one layer cannot truncate the other layer's candidate pool. Once both layer buckets are full the remaining file
// walk stops entirely.
func (e *Engine) collectTiered(ws []string, match func(string) bool, fileKeeps func(string) bool, filter *searchFilter,
	extraDirs []string, messages bool, perLayerCap int, needRankMeta bool, proximityMode bool, kindFilter string,
	skipPath func(rel string) bool, skips []func(line string) bool, coverage *searchCoverage,
) []tieredHit {
	recording := e.Store.recordingSearchView()
	folded := e.foldedMeetingFiles() // a folded meeting's item, which List leaves out
	gen := e.find.begin()
	o := e.searchFiles()
	ordered := slices.Clone(o.files)
	sort.SliceStable(ordered, func(i, j int) bool { return searchFileTier(ordered[i].rel) < searchFileTier(ordered[j].rel) })

	var out []tieredHit
	// Reserve a counting budget for each layer. A common term in derived
	// summaries must not stop the search before reaching original records.
	scanCap := perLayerCap
	if coverage != nil {
		scanCap = coverage.maxCount
		if kindFilter == "" {
			scanCap /= 2
		}
	}
	var scanned [2]int
	remaining := func(layer int) int {
		n := scanCap - scanned[layer]
		if coverage != nil {
			return min(n, coverage.maxCount-coverage.total)
		}
		return n
	}
	bothFull := func() bool {
		if coverage.full() {
			return true
		}
		if kindFilter != "" && kindFilter != KindProject && kindFilter != KindTopic {
			return scanned[layerOriginal] >= scanCap
		}
		return scanned[layerOriginal] >= scanCap && scanned[layerDerived] >= scanCap
	}
	scanFile := func(p string) {
		rel, err := filepath.Rel(e.Store.Dir, p)
		inStore := err == nil && !strings.HasPrefix(rel, "..")
		if !inStore {
			rel = p
		}
		rel = filepath.ToSlash(rel)
		if inStore && !kbSearchAllowed(rel) {
			return
		}
		if kindFilter != "" && !strings.HasPrefix(rel, kindFilter+"/") {
			return
		}
		if skipPath != nil && skipPath(rel) || inStore && folded(rel) {
			return
		}
		layer := searchLayerOf(rel)
		if remaining(layer) == 0 {
			return
		}
		t, _, ok := e.searchText(p, gen, recording)
		if !ok || !fileKeeps(t.lower) {
			return
		}
		if isUntitledDocStubContent(rel, t.raw) {
			return
		}
		var recency time.Time
		if needRankMeta || proximityMode {
			recency = hitRecency(rel, p)
		}
		if proximityMode {
			rem := remaining(layer)
			for _, snippet := range proximitySnippets(t, ws, skips, rem) {
				coverage.match(rel, t.raw)
				scanned[layer]++
				if scanned[layer] > perLayerCap {
					continue
				}
				out = append(out, tieredHit{
					Hit:        Hit{Path: rel, Line: snippet},
					Layer:      layer,
					WordHits:   len(ws),
					WindowHits: len(ws),
					Recency:    recency,
				})
			}
			return
		}
		if needRankMeta {
			lines := nonEmptyLines(t, skips)
			for i, ln := range lines {
				if remaining(layer) == 0 {
					return
				}
				if !hasAny(ln.folded, ws) {
					continue
				}
				coverage.match(rel, t.raw)
				scanned[layer]++
				if scanned[layer] > perLayerCap {
					continue
				}
				out = append(out, tieredHit{
					Hit:        Hit{Path: rel, Line: clip(ln.trimmed, 300)},
					Layer:      layer,
					WordHits:   countWordHits(ln.folded, ws),
					WindowHits: windowWordHits(lines, i, ws),
					Recency:    recency,
				})
			}
			return
		}
		for _, l := range strings.Split(t.raw, "\n") {
			if remaining(layer) == 0 {
				return
			}
			if !match(l) || lineSkipped(l, skips) {
				continue
			}
			coverage.match(rel, t.raw)
			scanned[layer]++
			if scanned[layer] > perLayerCap {
				continue
			}
			out = append(out, tieredHit{
				Hit:   Hit{Path: rel, Line: clip(strings.TrimSpace(l), 300)},
				Layer: layer,
			})
		}
	}

	scanEnts := func(l []*dirEnt) {
		if len(l) == 0 || bothFull() {
			return
		}
		if filter == nil {
			for _, d := range l {
				if bothFull() {
					return
				}
				if !kbSearchAllowed(d.rel) {
					continue
				}
				if kindFilter != "" && !strings.HasPrefix(d.rel, kindFilter+"/") {
					continue
				}
				scanFile(d.path)
			}
			return
		}
		workers := max(1, min(8, runtime.NumCPU()))
		var skipMask []bool
		for n := 64; len(l) > 0 && !bothFull(); n = min(2*n, 8192) {
			part := l[:min(n, len(l))]
			l = l[len(part):]
			skipMask = append(skipMask[:0], make([]bool, len(part))...)
			each(len(part), workers, func(i int) {
				d := part[i]
				if !kbSearchAllowed(d.rel) {
					skipMask[i] = true
					return
				}
				if kindFilter != "" && !strings.HasPrefix(d.rel, kindFilter+"/") {
					skipMask[i] = true
					return
				}
				if skipPath != nil && skipPath(d.rel) || folded(d.rel) {
					skipMask[i] = true
					return
				}
				if remaining(searchLayerOf(d.rel)) == 0 {
					skipMask[i] = true
					return
				}
				if recordingViewFile(d.rel) {
					return // recording view bypasses disk stat; never pruned by index
				}
				st := statFile(d.path)
				skipMask[i] = st.ok && filter.skip(d.rel, st)
			})
			for i, d := range part {
				if bothFull() {
					return
				}
				if !skipMask[i] {
					scanFile(d.path)
				}
			}
		}
	}

	scanEnts(ordered)
	if kindFilter == "" && scanned[layerOriginal] < scanCap {
		for _, dir := range extraDirs {
			_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if d.IsDir() && p != dir && strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir // .git and the like, as SearchRankedFiltered does
				}
				if !d.IsDir() && strings.HasSuffix(p, ".md") {
					if scanned[layerOriginal] >= scanCap {
						return filepath.SkipAll // extra notes only supply original records
					}
					scanFile(p)
				}
				return nil
			})
		}
	}
	if scanned[layerOriginal] < scanCap && messages && (kindFilter == "" || kindFilter == KindChat) {
		scanEnts(o.days)
	}
	if kindFilter == "" && scanned[layerOriginal] < scanCap {
		scanEnts(o.moments)
	}
	return out
}

// derivedQuota is the maximum number of derived-layer hits a limit-sized result may carry. The derived share is
// the quarter share with a floor of two in the normal range, but it is never allowed to eat more than half the
// slots (the original-first goal): d = min(max(limit/4, 2), limit/2). Thus limit 1 -> 0 (the single slot is
// original-first), limit 2-3 -> 1, limit 4-11 -> 2, limit >= 12 -> limit/4. Callers cut the cap to the available
// count and backfill spare slots across layers.
func derivedQuota(limit, derivedAvailable int) int {
	if limit <= 0 || derivedAvailable <= 0 {
		return 0
	}
	return min(max(limit/4, 2), limit/2)
}

// rankLayerForRelaxed orders one layer's candidates for the relaxed result: matched-word count descending,
// then recency descending, then nearby-line window coverage descending, then path for a deterministic order.
// The AND path keeps the collector's scan order.
func rankLayerForRelaxed(hits []tieredHit) {
	sort.SliceStable(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.WordHits != b.WordHits {
			return a.WordHits > b.WordHits
		}
		if !a.Recency.Equal(b.Recency) {
			return a.Recency.After(b.Recency)
		}
		if a.WindowHits != b.WindowHits {
			return a.WindowHits > b.WindowHits
		}
		return a.Path < b.Path
	})
}

// selectTiered applies the per-layer quota with cross-layer backfill and then orders the selected hits for
// display. In relaxed mode each layer is ranked by matched words then recency before the quota cut and the final
// order is the same key globally; in AND mode each layer keeps its canonical scan rank and the merge puts primary
// records before derived pages at equal match relevance, so a derived page can never outrank an original record
// carrying the same query words.
func selectTiered(cands []tieredHit, limit int, relaxed bool) []tieredHit {
	var original, derived []tieredHit
	for _, h := range cands {
		if h.Layer == layerDerived {
			derived = append(derived, h)
		} else {
			original = append(original, h)
		}
	}
	if relaxed {
		rankLayerForRelaxed(original)
		rankLayerForRelaxed(derived)
	}

	dCap := derivedQuota(limit, len(derived))
	dSel := derived[:min(dCap, len(derived))]
	oBudget := limit - len(dSel)
	oSel := original[:min(oBudget, len(original))]

	selected := make([]tieredHit, 0, limit)
	selected = append(selected, oSel...)
	selected = append(selected, dSel...)
	// The original layer could not fill its budget: backfill the spare slots with more derived hits, beyond the
	// quarter cap only because no original candidates remain.
	if len(oSel) < oBudget {
		need := oBudget - len(oSel)
		rest := derived[len(dSel):]
		selected = append(selected, rest[:min(need, len(rest))]...)
	}

	sort.SliceStable(selected, func(i, j int) bool {
		a, b := selected[i], selected[j]
		if relaxed {
			if a.WordHits != b.WordHits {
				return a.WordHits > b.WordHits
			}
			if !a.Recency.Equal(b.Recency) {
				return a.Recency.After(b.Recency)
			}
			if a.WindowHits != b.WindowHits {
				return a.WindowHits > b.WindowHits
			}
		}
		// Equal match relevance: primary records precede derived pages (layerOriginal = 0 < layerDerived = 1).
		if a.Layer != b.Layer {
			return a.Layer < b.Layer
		}
		if relaxed && a.Path != b.Path {
			return a.Path < b.Path
		}
		return false // stable sort keeps the layer's quota rank (scan order for AND, ranked order for OR)
	})
	if len(selected) > limit {
		selected = selected[:limit]
	}
	return selected
}

// searchTiered is the all-kinds query entry: tier-quota interleaving with layer labels, .search/ index pruning,
// and zero-hit fallback (script-split AND -> paragraph/nearby-line proximity AND -> CJK bigram / multi-term OR).
func (e *Engine) searchTiered(query string, messages bool, limit int, skipPath func(rel string) bool,
	skip ...func(line string) bool,
) searchReport {
	return e.searchTieredScoped(query, "", messages, limit, skipPath, skip...)
}

func (e *Engine) searchTieredScoped(query, kindFilter string, messages bool, limit int, skipPath func(rel string) bool,
	skip ...func(line string) bool,
) searchReport {
	return e.searchTieredCovered(nil, query, kindFilter, messages, limit, skipPath, skip...)
}

func (e *Engine) searchTieredCovered(coverage *searchCoverage, query, kindFilter string, messages bool, limit int, skipPath func(rel string) bool,
	skip ...func(line string) bool,
) searchReport {
	ws := words(query)
	report := searchReport{Query: query, Words: ws}
	if len(ws) == 0 || limit <= 0 {
		return report
	}

	// Both match modes use the same directory probes for this search.
	var extraDirs []string
	if kindFilter == "" {
		for _, dir := range e.ExtraDirs {
			readable, unanswered := e.extraDirAnswers(dir)
			if readable {
				extraDirs = append(extraDirs, dir)
			}
			if unanswered {
				report.SkippedExtraDirs++
			}
		}
	}

	// Stage 1: strict same-line AND on whitespace-split words (pruned by .search/ index when available).
	andFilter := e.searchFilter(ws)
	andHits := e.collectTiered(ws, matcher(query), func(lowered string) bool { return hasAll(lowered, ws) },
		andFilter, extraDirs, messages, limit, false, false, kindFilter, skipPath, skip, coverage)
	if len(andHits) > 0 {
		report.Hits = selectTiered(andHits, limit, false)
		return report
	}

	// Stage 1b: if CJK/script or punctuation splitting yields multiple sub-tokens (e.g. "iOS卡顿" -> ["ios", "卡顿"]),
	// try same-line AND on those sub-tokens before relaxing across lines.
	sTokens := scriptTokens(query)
	var sFilter *searchFilter
	if len(sTokens) >= 2 && !slices.Equal(sTokens, ws) {
		sFilter = e.searchFilter(sTokens)
		segMatch := func(l string) bool { return hasAll(fold(l), sTokens) }
		segHits := e.collectTiered(sTokens, segMatch, func(lowered string) bool { return hasAll(lowered, sTokens) },
			sFilter, extraDirs, messages, limit, false, false, kindFilter, skipPath, skip, coverage)
		if len(segHits) > 0 {
			report.Words = sTokens
			report.Hits = selectTiered(segHits, limit, false)
			return report
		}
	}

	// Stage 2: paragraph / nearby-line proximity AND when 2+ tokens exist (heading + bullets, adjacent lines),
	// or when an unspaced CJK compound of 4+ runes splits into boundary anchors (e.g. "知识库检索" -> "知识"+"检索").
	proxTerms := sTokens
	if len(proxTerms) < 2 {
		proxTerms = cjkAnchorTerms(sTokens)
	}
	if len(proxTerms) >= 2 {
		proxFilter := sFilter
		if proxFilter == nil || !slices.Equal(proxTerms, sTokens) {
			if slices.Equal(proxTerms, ws) {
				proxFilter = andFilter
			} else {
				proxFilter = e.searchFilter(proxTerms)
			}
		}
		// If CJK anchors differ from ws, first try same-line AND on the anchors (e.g. "知识库的检索优化").
		if !slices.Equal(proxTerms, sTokens) {
			anchorMatch := func(l string) bool { return hasAll(fold(l), proxTerms) }
			anchorHits := e.collectTiered(proxTerms, anchorMatch, func(lowered string) bool { return hasAll(lowered, proxTerms) },
				proxFilter, extraDirs, messages, limit, false, false, kindFilter, skipPath, skip, coverage)
			if len(anchorHits) > 0 {
				report.Words = proxTerms
				report.Fallback = true
				report.FallbackMode = fallbackProximity
				report.Hits = selectTiered(anchorHits, limit, false)
				return report
			}
		}
		pool := max(limit*4, 80)
		proxHits := e.collectTiered(proxTerms, nil, func(lowered string) bool { return hasAll(lowered, proxTerms) },
			proxFilter, extraDirs, messages, pool, false, true, kindFilter, skipPath, skip, coverage)
		if len(proxHits) > 0 {
			report.Words = proxTerms
			report.Fallback = true
			report.FallbackMode = fallbackProximity
			report.Hits = selectTiered(proxHits, limit, true)
			return report
		}
	}

	// Stage 3: relaxed ranked OR over CJK-bigram-expanded terms (for multi-word queries or CJK compounds >= 3 chars).
	relaxedTerms := expandCJKTerms(sTokens)
	if len(relaxedTerms) < 2 {
		return report
	}

	// Relaxed mode ranks by matched-term count, surrounding window coverage and recency, so give each layer a wider
	// candidate pool than the final cap; the pool stays bounded and pruned by the union .search/ filter.
	pool := max(limit*6, 120)
	orFilter := e.searchFilterAny(relaxedTerms)
	orHits := e.collectTiered(relaxedTerms, orLineMatcher(relaxedTerms), func(lowered string) bool { return hasAny(lowered, relaxedTerms) },
		orFilter, extraDirs, messages, pool, true, false, kindFilter, skipPath, skip, coverage)
	if len(orHits) == 0 {
		return report
	}
	report.Words = relaxedTerms
	report.Fallback = true
	report.FallbackMode = fallbackRelaxedOR
	report.Hits = selectTiered(orHits, limit, true)
	return report
}

// SearchTieredText runs the tiered search and returns the rendered kb_search tool output. It is the root-package
// entry point: the report types stay inside kb. The caller supplies the localized empty-result message when
// there are neither hits nor notices.
func (e *Engine) SearchTieredText(query string, messages bool, limit int, skipPath func(rel string) bool,
	skip ...func(line string) bool,
) string {
	return FormatSearchReport(e.searchTiered(query, messages, limit, skipPath, skip...))
}

// SearchKindText runs SearchKindFiltered first, preserving the historical "path: line" format when exact same-line
// hits exist; when zero hits are returned on a multi-term or CJK compound query, it relaxes within the requested kind
// using paragraph proximity AND / CJK bigram OR.
func (e *Engine) SearchKindText(query, kind string, messages bool, limit int, skipPath func(rel string) bool,
	skip ...func(line string) bool,
) string {
	hits := e.SearchKindFiltered(query, kind, messages, limit, skipPath, skip...)
	if len(hits) > 0 {
		return FormatSearchHits(hits)
	}
	rep := e.searchTieredScoped(query, kind, messages, limit, skipPath, skip...)
	if len(rep.Hits) == 0 {
		return ""
	}
	return FormatSearchReport(rep)
}

// FormatSearchReport renders a tiered report in the kb_search tool's existing "path: line" style, with a stable
// source-layer tag on every hit and notices for unanswered extra directories and relaxed matching.
func FormatSearchReport(report searchReport) string {
	var b strings.Builder
	switch report.SkippedExtraDirs {
	case 0:
	case 1:
		fmt.Fprintf(&b, "[skipped] 1 extra notes folder did not answer within %s; its notes were not searched.\n", extraDirProbeBudget)
	default:
		fmt.Fprintf(&b, "[skipped] %d extra notes folders did not answer within %s; their notes were not searched.\n",
			report.SkippedExtraDirs, extraDirProbeBudget)
	}
	if report.Fallback {
		if report.FallbackMode == fallbackProximity {
			fmt.Fprintf(&b, "[fallback] no single line matched all %d query term(s) (%s); matched across nearby lines in the same entry/paragraph, ordered by recency.\n",
				len(report.Words), strings.Join(report.Words, " "))
		} else {
			fmt.Fprintf(&b, "[fallback] no line matched all %d query word(s) (%s); relaxed to any-word match, ordered by matched-word count then recency.\n",
				len(report.Words), strings.Join(report.Words, " "))
		}
	}
	for _, h := range report.Hits {
		fmt.Fprintf(&b, "%s %s: %s\n", searchLayerTag(h.Layer), h.Path, h.Line)
	}
	return b.String()
}

// FormatSearchHits renders plain line hits (the kind-filtered kb_search path) in the historical "path: line"
// format, keeping that output unchanged.
func FormatSearchHits(hits []Hit) string {
	var b strings.Builder
	for _, hit := range hits {
		fmt.Fprintf(&b, "%s: %s\n", hit.Path, hit.Line)
	}
	return b.String()
}
