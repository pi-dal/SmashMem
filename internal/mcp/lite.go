package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
)

func (s *Server) liteToolSchemas() []map[string]any {
	t := func(name, desc string, props map[string]any, req ...string) map[string]any {
		schema := map[string]any{"type": "object", "properties": props}
		if len(req) > 0 {
			schema["required"] = req
		}
		return map[string]any{"name": name, "description": desc, "inputSchema": schema}
	}
	str := func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	num := func(d string) map[string]any { return map[string]any{"type": "integer", "description": d} }
	bl := func(d string) map[string]any { return map[string]any{"type": "boolean", "description": d} }
	arr := func(d string) map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": d}
	}

	return []map[string]any{
		t("smash_recall", "Recall verified Layer-D project memories (decisions, facts, procedures) with dependency closure verification.", map[string]any{
			"query":          str("Optional FTS query; omit to list top active memories"),
			"workspace":      str("Project directory path to isolate recall (pass cwd)"),
			"all_workspaces": bl("Search across all projects instead of isolating to workspace"),
			"unit_type":      str("Optional filter: decision|fact|preference|procedure|insight|plan"),
			"limit":          num("Max memories (default 8, max 30)"),
			"compact":        bl("Emit ultra-compact 1-line workspace index entries for session-start micro-briefing"),
		}),
		t("smash_raw", "Search raw M0 agent session transcripts returning compact 320B excerpts (or full text with verbatim=true).", map[string]any{
			"query":             str("Optional FTS query; omit for recent timeline"),
			"workspace":         str("Project directory path to filter sessions"),
			"all_workspaces":    bl("Search across all projects"),
			"verbatim":          bl("Return full projection text instead of 320B excerpt"),
			"exclude_source_id": str("Optional live self-session source ID to exclude"),
			"cursor":            str("Pagination cursor from previous call"),
			"limit":             num("Max hits (default 8, max 30)"),
		}),
		t("smash_trace", "Trace dependency closure, revision history, execution backtrace, blast radius, or rewound contrasts for a memory or session.", map[string]any{
			"target":      str("Memory doc ID (mem-...), graph node (D:..., M0:...), or thread/session ID"),
			"mode":        str("closure (default) | history | backtrace | blast_radius | contrasts"),
			"artifact_id": str("Optional Layer-E output artifact ID for hierarchical session backtrace"),
		}, "target"),
		t("smash_remember", "Save, link, or withdraw a durable Layer-D memory only when explicitly requested by the user.", map[string]any{
			"action":    str("add (default) | link | withdraw"),
			"body":      str("Memory content (required for add)"),
			"title":     str("Short title (for add)"),
			"unit_type": str("decision|fact|preference|procedure|insight|plan"),
			"labels":    arr("Optional tags"),
			"workspace": str("Project workspace path to scope this memory"),
			"doc":       str("Target memory doc ID (for withdraw, link source, or explicit ID on add)"),
			"link_kind": str("requires|corrects|supplements|supersedes|related"),
			"dst_doc":   str("Target memory doc ID when creating a typed link"),
		}),
	}
}

func (s *Server) callSmashRecall(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Query         string `json:"query"`
		Workspace     string `json:"workspace"`
		AllWorkspaces bool   `json:"all_workspaces"`
		UnitType      string `json:"unit_type"`
		Limit         int    `json:"limit"`
		Compact       bool   `json:"compact"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return "", err
		}
	}
	limit := a.Limit
	if limit <= 0 {
		limit = 8
	}
	if limit > 30 {
		limit = 30
	}
	fetchLimit := limit
	if a.Compact {
		fetchLimit = max(limit*2, 12)
		if fetchLimit > 30 {
			fetchLimit = 30
		}
	}

	mems, err := s.store.ListMemoriesWithOpts(ctx, store.ListMemoriesOptions{
		Query:         a.Query,
		UnitType:      a.UnitType,
		Workspace:     a.Workspace,
		AllWorkspaces: a.AllWorkspaces,
		Limit:         fetchLimit,
	})
	if err != nil {
		return "", err
	}

	scopeNote := "all workspaces"
	if ws := store.NormalizeWorkspacePath(a.Workspace); ws != "" && !a.AllWorkspaces {
		scopeNote = "workspace=" + store.ShortenHomePath(ws)
	}
	if len(mems) == 0 {
		return fmt.Sprintf("[smash_recall] 0 memories (%s)", scopeNote), nil
	}

	if a.Compact {
		ordered := prioritizeCompactMemories(mems)
		lines := make([]string, 0, min(limit, len(ordered)))
		for _, m := range ordered {
			if len(lines) >= limit {
				break
			}
			del, derr := s.store.ReadDelivery(ctx, []string{m.ID})
			if derr != nil || len(del.Withheld) > 0 {
				continue
			}
			lines = append(lines, formatCompactMemoryLine(m))
		}
		if len(lines) == 0 {
			return fmt.Sprintf("[smash_recall] 0 memories (%s)", scopeNote), nil
		}
		var b strings.Builder
		fmt.Fprintf(&b, "[smash_recall] %d memories (%s)\n", len(lines), scopeNote)
		b.WriteString(strings.Join(lines, "\n"))
		return b.String(), nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[smash_recall] %d memories (%s)\n", len(mems), scopeNote)
	for i, m := range mems {
		del, derr := s.store.ReadDelivery(ctx, []string{m.ID})
		if derr != nil || len(del.Withheld) > 0 {
			// Fail-closed: name withheld dependency reasons without exposing dependent body or body-derived title.
			reasons := formatWithheldReasons(del.Withheld, derr)
			fmt.Fprintf(&b, "%d. %s [%s] [closure:withheld %s]\n", i+1, m.Doc, m.UnitType, reasons)
			continue
		}

		var deps []pgstore.Node
		for _, n := range del.Closure.Nodes {
			if n.Anchor.Doc != m.Doc {
				deps = append(deps, n)
			}
		}
		closureTag := "closure:ok"
		if len(deps) > 0 {
			closureTag = fmt.Sprintf("closure:ok, +%d deps", len(deps))
		}
		wsTag := ""
		if m.Workspace != "" && (a.AllWorkspaces || strings.TrimSpace(a.Workspace) == "") {
			wsTag = " [ws:" + store.ShortenHomePath(m.Workspace) + "]"
		}
		fmt.Fprintf(&b, "%d. %s [%s] %s (%s)%s\n", i+1, m.Doc, m.UnitType, m.Title, closureTag, wsTag)
		fmt.Fprintf(&b, "   %s\n", indentMultiline(strings.TrimSpace(m.Body), "   "))
		for _, dn := range deps {
			fmt.Fprintf(&b, "   dep %s: %s\n", dn.Anchor.Doc, compactOneLine(dn.Body, 160))
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func (s *Server) callSmashRaw(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Query           string `json:"query"`
		Workspace       string `json:"workspace"`
		AllWorkspaces   bool   `json:"all_workspaces"`
		Verbatim        bool   `json:"verbatim"`
		ExcludeSourceID string `json:"exclude_source_id"`
		Cursor          string `json:"cursor"`
		Limit           int    `json:"limit"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return "", err
		}
	}
	limit := a.Limit
	if limit <= 0 {
		limit = 8
	}
	if limit > 30 {
		limit = 30
	}
	mode := "excerpt"
	if a.Verbatim {
		mode = "verbatim"
	}

	res, err := s.store.SearchM0Paged(ctx, store.M0SearchRequest{
		Query:           a.Query,
		Workspace:       a.Workspace,
		AllWorkspaces:   a.AllWorkspaces,
		Limit:           limit,
		Cursor:          a.Cursor,
		ExcludeSourceID: a.ExcludeSourceID,
		DisclosureMode:  mode,
	})
	if err != nil {
		return "", err
	}

	scopeNote := "all workspaces"
	if ws := store.NormalizeWorkspacePath(a.Workspace); ws != "" && !a.AllWorkspaces {
		scopeNote = "workspace=" + store.ShortenHomePath(ws)
	}
	if len(res.Hits) == 0 {
		return fmt.Sprintf("[smash_raw] 0 hits (%s, mode=%s)", scopeNote, mode), nil
	}

	threadMeta := s.lookupThreadsBySources(ctx, res.Hits)
	var b strings.Builder
	fmt.Fprintf(&b, "[smash_raw] %d hits (%s, mode=%s)\n", len(res.Hits), scopeNote, mode)
	for i, h := range res.Hits {
		tLabel := h.SourceID
		if meta, ok := threadMeta[h.SourceID]; ok {
			tLabel = meta
		}
		fmt.Fprintf(&b, "%d. %s (seq=%d, %s)\n", i+1, h.ProjectionID, h.Seq, tLabel)
		fmt.Fprintf(&b, "   %s\n", indentMultiline(strings.TrimSpace(h.Body), "   "))
	}
	if res.NextCursor != "" {
		fmt.Fprintf(&b, "next_cursor=%s", res.NextCursor)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func (s *Server) callSmashTrace(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Target     string `json:"target"`
		Mode       string `json:"mode"`
		ArtifactID string `json:"artifact_id"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", err
	}
	target := strings.TrimSpace(a.Target)
	if target == "" {
		return "", errors.New("target is required")
	}
	mode := strings.ToLower(strings.TrimSpace(a.Mode))
	if mode == "" {
		mode = "closure"
	}

	switch mode {
	case "closure":
		docID := strings.TrimPrefix(target, "D:")
		del, err := s.store.ReadDelivery(ctx, []string{docID})
		if err != nil {
			return "", err
		}
		if len(del.Withheld) > 0 {
			return fmt.Sprintf("[smash_trace closure %s] withheld: %s", docID, formatWithheldReasons(del.Withheld, nil)), nil
		}
		var b strings.Builder
		fmt.Fprintf(&b, "[smash_trace closure %s] ok (%d nodes, %d edges)\n", docID, len(del.Closure.Nodes), len(del.Closure.Edges))
		for _, n := range del.Closure.Nodes {
			m, merr := s.store.GetMemory(ctx, n.Anchor.Doc, n.Anchor.Revision, n.Anchor.EID)
			projs := ""
			if merr == nil && len(m.Projections) > 0 {
				projs = " m0=" + strings.Join(m.Projections, ",")
			}
			fmt.Fprintf(&b, "- %s%s: %s\n", n.Anchor.String(), projs, compactOneLine(n.Body, 200))
		}
		for _, e := range del.Closure.Edges {
			fmt.Fprintf(&b, "  edge %s -[%s]-> %s\n", e.Src.String(), e.Kind, e.Dst.String())
		}
		return strings.TrimRight(b.String(), "\n"), nil

	case "history":
		docID := strings.TrimPrefix(target, "D:")
		hist, err := s.store.MemoryHistory(ctx, docID)
		if err != nil {
			return "", err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "[smash_trace history %s] %d revisions\n", docID, len(hist))
		for _, m := range hist {
			if !m.Visible || m.Status == "withdrawn" {
				why := m.WithheldWhy
				if why == "" {
					why = m.Status
				}
				fmt.Fprintf(&b, "- @%d#%s [%s]\n", m.Revision, m.EID, why)
				continue
			}
			del, derr := s.store.ReadDelivery(ctx, []string{m.ID})
			if derr != nil || len(del.Withheld) > 0 {
				fmt.Fprintf(&b, "- @%d#%s [withheld]\n", m.Revision, m.EID)
				continue
			}
			fmt.Fprintf(&b, "- @%d#%s [%s/%s] %s: %s\n", m.Revision, m.EID, m.Status, m.UnitType, m.Title, compactOneLine(m.Body, 160))
		}
		return strings.TrimRight(b.String(), "\n"), nil

	case "backtrace":
		if strings.TrimSpace(a.ArtifactID) != "" {
			res, err := s.store.BacktraceSession(ctx, store.BacktraceRequest{
				SessionID:        target,
				OutputArtifactID: strings.TrimSpace(a.ArtifactID),
			})
			if err != nil {
				return "", err
			}
			rawJSON, _ := json.Marshal(res)
			return fmt.Sprintf("[smash_trace backtrace %s -> %s]\n%s", target, a.ArtifactID, truncateRunes(string(rawJSON), 2400)), nil
		}
		nodeID := normalizeGraphNodeID(target)
		res, err := s.store.RunAnalyzer(ctx, "backtrace", store.AnalysisRequest{NodeID: nodeID})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("[smash_trace backtrace %s] %s (nodes=%v)", nodeID, res.Summary, res.HighlightNodes), nil

	case "blast_radius", "blast":
		nodeID := normalizeGraphNodeID(target)
		res, err := s.store.RunAnalyzer(ctx, "blast_radius", store.AnalysisRequest{NodeID: nodeID})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("[smash_trace blast_radius %s] %s (affected=%v)", nodeID, res.Summary, res.HighlightNodes), nil

	case "contrasts":
		items, err := s.store.ThreadRewoundContrasts(ctx, target)
		if err != nil {
			return "", err
		}
		if len(items) == 0 {
			return fmt.Sprintf("[smash_trace contrasts %s] 0 rewound contrasts", target), nil
		}
		var b strings.Builder
		fmt.Fprintf(&b, "[smash_trace contrasts %s] %d fork(s)\n", target, len(items))
		for i, c := range items {
			fmt.Fprintf(&b, "%d. step %d: active=%s vs rewound=%s (+%d/-%d vis)\n",
				i+1, c.ForkStep, c.ActiveEdgeID, c.InactiveEdgeID, len(c.AddedVisIDs), len(c.RemovedVisIDs))
		}
		return strings.TrimRight(b.String(), "\n"), nil

	default:
		return "", fmt.Errorf("unknown trace mode %q (want closure|history|backtrace|blast_radius|contrasts)", a.Mode)
	}
}

func (s *Server) callSmashRemember(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Action    string   `json:"action"`
		Doc       string   `json:"doc"`
		Title     string   `json:"title"`
		Body      string   `json:"body"`
		UnitType  string   `json:"unit_type"`
		Labels    []string `json:"labels"`
		Workspace string   `json:"workspace"`
		LinkKind  string   `json:"link_kind"`
		DstDoc    string   `json:"dst_doc"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", err
	}
	action := strings.ToLower(strings.TrimSpace(a.Action))
	if action == "" {
		action = "add"
	}

	switch action {
	case "add":
		if strings.TrimSpace(a.Body) == "" {
			return "", errors.New("body is required for smash_remember action=add")
		}
		unitType := strings.TrimSpace(a.UnitType)
		if unitType == "" {
			unitType = "decision"
		}
		var links []pgstore.Link
		if strings.TrimSpace(a.LinkKind) != "" && strings.TrimSpace(a.DstDoc) != "" {
			dst, err := s.store.GetMemory(ctx, strings.TrimSpace(a.DstDoc), 0, "e1")
			if err != nil {
				return "", fmt.Errorf("link target %s: %w", a.DstDoc, err)
			}
			if !dst.Visible || dst.Status == "withdrawn" {
				return "", fmt.Errorf("link target %s: %w", a.DstDoc, store.ErrMemoryWithdrawn)
			}
			links = append(links, pgstore.Link{
				Src:  "e1",
				Kind: strings.TrimSpace(a.LinkKind),
				Dst:  pgstore.Anchor{Doc: dst.Doc, Revision: dst.Revision, EID: dst.EID},
			})
		}
		m, err := s.store.AddMemory(ctx, store.AddMemoryInput{
			Doc:       a.Doc,
			Title:     a.Title,
			Body:      a.Body,
			UnitType:  unitType,
			Labels:    a.Labels,
			Origin:    "mcp",
			Workspace: a.Workspace,
			Links:     links,
		})
		if err != nil {
			return "", err
		}
		wsSuffix := ""
		if m.Workspace != "" {
			wsSuffix = ", workspace=" + store.ShortenHomePath(m.Workspace)
		}
		return fmt.Sprintf("[smash_remember] saved %s (%s%s)", m.ID, m.UnitType, wsSuffix), nil

	case "link":
		if strings.TrimSpace(a.Doc) == "" || strings.TrimSpace(a.LinkKind) == "" || strings.TrimSpace(a.DstDoc) == "" {
			return "", errors.New("doc, link_kind, and dst_doc are required for action=link")
		}
		m, err := s.store.LinkMemories(ctx, strings.TrimSpace(a.Doc), strings.TrimSpace(a.LinkKind), strings.TrimSpace(a.DstDoc))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("[smash_remember] linked %s -[%s]-> %s (%s)", a.Doc, a.LinkKind, a.DstDoc, m.ID), nil

	case "withdraw":
		if strings.TrimSpace(a.Doc) == "" {
			return "", errors.New("doc is required for action=withdraw")
		}
		rev, err := s.store.WithdrawMemory(ctx, strings.TrimSpace(a.Doc))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("[smash_remember] withdrew %s (@%d)", a.Doc, rev), nil

	default:
		return "", fmt.Errorf("unknown action %q (want add|link|withdraw)", a.Action)
	}
}

func (s *Server) lookupThreadsBySources(ctx context.Context, hits []pgstore.ProjectionHit) map[string]string {
	srcSet := make(map[string]bool, len(hits))
	for _, h := range hits {
		if h.SourceID != "" {
			srcSet[h.SourceID] = true
		}
	}
	if len(srcSet) == 0 {
		return nil
	}
	srcs := make([]string, 0, len(srcSet))
	for k := range srcSet {
		srcs = append(srcs, k)
	}
	rows, err := s.store.DB().Query(ctx, `SELECT source_id, source_kind, title, workspace FROM sm_threads WHERE scope=$1 AND source_id = ANY($2)`,
		s.store.Scope(), srcs)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make(map[string]string, len(srcs))
	for rows.Next() {
		var srcID, kind, title, ws string
		if rows.Scan(&srcID, &kind, &title, &ws) == nil {
			lbl := kind
			if strings.TrimSpace(title) != "" {
				lbl += ": " + compactOneLine(title, 56)
			}
			if ws != "" {
				lbl += " [" + store.ShortenHomePath(ws) + "]"
			}
			out[srcID] = lbl
		}
	}
	return out
}

func formatWithheldReasons(ws []pgstore.WithheldSeed, derr error) string {
	if derr != nil {
		return derr.Error()
	}
	var parts []string
	seen := map[string]bool{}
	for _, seed := range ws {
		for _, w := range seed.Withheld {
			item := fmt.Sprintf("%s@%d:%s", w.Doc, w.Revision, w.Reason)
			if !seen[item] {
				seen[item] = true
				parts = append(parts, item)
			}
		}
	}
	if len(parts) == 0 {
		return "withheld"
	}
	return strings.Join(parts, ", ")
}

func normalizeGraphNodeID(target string) string {
	t := strings.TrimSpace(target)
	if strings.HasPrefix(t, "D:") || strings.HasPrefix(t, "E:") || strings.HasPrefix(t, "M0:") || strings.HasPrefix(t, "OV:") {
		return t
	}
	if strings.HasPrefix(t, "src-") {
		return "M0:" + t
	}
	return "D:" + t
}

func compactOneLine(s string, maxBytes int) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	return truncateRunes(clean, maxBytes)
}

func prioritizeCompactMemories(mems []store.Memory) []store.Memory {
	tier1 := make([]store.Memory, 0, len(mems))
	tier2 := make([]store.Memory, 0, len(mems))
	for _, m := range mems {
		switch strings.ToLower(strings.TrimSpace(m.UnitType)) {
		case "decision", "preference", "procedure":
			tier1 = append(tier1, m)
		default:
			tier2 = append(tier2, m)
		}
	}
	return append(tier1, tier2...)
}

func formatCompactMemoryLine(m store.Memory) string {
	normTitle := strings.Join(strings.Fields(strings.TrimSpace(m.Title)), " ")
	normBody := strings.Join(strings.Fields(strings.TrimSpace(m.Body)), " ")
	if compactTitleDistinct(normTitle, normBody) {
		return fmt.Sprintf("- %s [%s] %s — %s", m.Doc, m.UnitType, compactOneLine(normTitle, 48), compactOneLine(normBody, 72))
	}
	summary := normBody
	if summary == "" {
		summary = normTitle
	}
	return fmt.Sprintf("- %s [%s] %s", m.Doc, m.UnitType, compactOneLine(summary, 96))
}

func compactTitleDistinct(normTitle, normBody string) bool {
	if normTitle == "" || normBody == "" {
		return false
	}
	if strings.EqualFold(normTitle, normBody) {
		return false
	}
	tPrefix := strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(normTitle, "…"), "..."))
	if len(tPrefix) >= 24 && strings.HasPrefix(strings.ToLower(normBody), strings.ToLower(tPrefix)) {
		return false
	}
	return true
}

func truncateRunes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func indentMultiline(s, indent string) string {
	return strings.ReplaceAll(s, "\n", "\n"+indent)
}

func (s *Server) recordToolHit(ctx context.Context, toolName string, rawArgs json.RawMessage, textOut string, durMs float64, callErr error) {
	// Skip pure diagnostic meta-tools so the Agent Hit Kanban stays focused on memory & trace operations.
	switch toolName {
	case "stats", "import_sessions", "graph_overlay_upsert", "graph_edge_type_register":
		return
	}
	var args struct {
		Query     string   `json:"query"`
		Workspace string   `json:"workspace"`
		Target    string   `json:"target"`
		Mode      string   `json:"mode"`
		Action    string   `json:"action"`
		Doc       string   `json:"doc"`
		DstDoc    string   `json:"dst_doc"`
		Title     string   `json:"title"`
		Docs      []string `json:"docs"`
		SQL       string   `json:"sql"`
		ThreadID  string   `json:"thread_id"`
		SessionID string   `json:"session_id"`
	}
	if len(rawArgs) > 0 {
		_ = json.Unmarshal(rawArgs, &args)
	}
	caller := callerFromContext(ctx, s.defaultAgent())
	q := strings.TrimSpace(args.Query)
	if q == "" {
		switch {
		case args.Target != "":
			if args.Mode != "" {
				q = args.Mode + " " + args.Target
			} else {
				q = args.Target
			}
		case args.Title != "":
			q = args.Title
		case args.Doc != "":
			q = args.Doc
		case len(args.Docs) > 0:
			q = strings.Join(args.Docs, ", ")
		case args.SQL != "":
			q = args.SQL
		}
	}

	outcome := "hit"
	var matched, withheld []string
	payloadBytes := len(textOut)

	if callErr != nil {
		outcome = "error"
		payloadBytes = 0
	} else {
		matched, withheld = extractHitDocTokens(toolName, textOut, args.Doc, args.DstDoc, args.Target)
		switch toolName {
		case "smash_recall":
			switch {
			case strings.HasPrefix(textOut, "[smash_recall] 0 memories"):
				outcome = "empty"
				payloadBytes = 0
			case len(matched) == 0 && len(withheld) > 0:
				outcome = "withheld"
			default:
				outcome = "hit"
			}
		case "smash_raw":
			if strings.HasPrefix(textOut, "[smash_raw] 0 hits") {
				outcome = "empty"
				payloadBytes = 0
			}
		case "smash_trace":
			if strings.Contains(textOut, "] withheld:") {
				outcome = "withheld"
			}
		case "smash_remember":
			switch strings.ToLower(strings.TrimSpace(args.Action)) {
			case "link":
				outcome = "linked"
			case "withdraw":
				outcome = "withdrawn"
			default:
				outcome = "saved"
			}
		case "memory_search":
			if strings.TrimSpace(textOut) == "[]" || strings.TrimSpace(textOut) == "null" {
				outcome = "empty"
				payloadBytes = 0
			}
		}
	}

	tid := caller.ThreadID
	if tid == "" {
		tid = args.ThreadID
	}
	sid := caller.SessionID
	if sid == "" {
		sid = args.SessionID
	}

	_, _ = s.store.RecordAgentHit(ctx, store.AgentHitInput{
		Agent:        caller.Agent,
		Transport:    caller.Transport,
		Action:       toolName,
		Outcome:      outcome,
		Workspace:    args.Workspace,
		SessionID:    sid,
		ThreadID:     tid,
		Query:        q,
		MatchedDocs:  matched,
		WithheldDocs: withheld,
		PayloadBytes: payloadBytes,
		DurationMs:   durMs,
	})
}

func extractHitDocTokens(toolName, textOut, argDoc, argDst, argTarget string) (matched []string, withheld []string) {
	lines := strings.Split(textOut, "\n")
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		isWithheldLine := strings.Contains(line, "[closure:withheld") || strings.Contains(line, "] withheld:")
		for _, tok := range strings.Fields(line) {
			clean := strings.Trim(tok, "[](),:;\"'")
			if idx := strings.IndexAny(clean, "@#"); idx > 0 {
				clean = clean[:idx]
			}
			clean = strings.TrimPrefix(clean, "D:")
			clean = strings.TrimPrefix(clean, "M0:")
			if strings.HasPrefix(clean, "mem-") || strings.HasPrefix(clean, "proj-") || strings.HasPrefix(clean, "src-") || strings.HasPrefix(clean, "p-") {
				if isWithheldLine {
					withheld = append(withheld, clean)
				} else {
					matched = append(matched, clean)
				}
			}
		}
	}
	if toolName == "smash_remember" && len(matched) == 0 {
		if argDoc != "" {
			matched = append(matched, argDoc)
		}
		if argDst != "" {
			matched = append(matched, argDst)
		}
	}
	if toolName == "smash_trace" && len(matched) == 0 && len(withheld) == 0 && argTarget != "" {
		matched = append(matched, strings.TrimPrefix(strings.TrimPrefix(argTarget, "D:"), "M0:"))
	}
	return matched, withheld
}
