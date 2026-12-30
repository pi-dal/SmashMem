package importers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
	_ "modernc.org/sqlite"
)

const agyParserVersion = "v3"

type AgyAdapter struct {
	defaultDir string
}

func NewAgyAdapter(dir string) *AgyAdapter { return &AgyAdapter{defaultDir: dir} }

func (a *AgyAdapter) Name() string        { return "agy" }
func (a *AgyAdapter) DisplayName() string { return "Google Antigravity (agy)" }
func (a *AgyAdapter) Format() string      { return "SQLite + Protobuf (~/.gemini/antigravity-cli)" }
func (a *AgyAdapter) DefaultDir() string  { return a.defaultDir }

func (a *AgyAdapter) openRO(dbPath string) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?mode=ro&_busy_timeout=2000", dbPath)
	return sql.Open("sqlite", dsn)
}

func (a *AgyAdapter) Discover(ctx context.Context, rootDir string, limit int) ([]DiscoveredItem, error) {
	dbPath := filepath.Join(rootDir, "conversation_summaries.db")
	db, err := a.openRO(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	q := `SELECT conversation_id, workspace_uris, step_count, last_modified_time
		FROM conversation_summaries
		WHERE step_count > 0
		ORDER BY last_modified_time DESC`
	if limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []DiscoveredItem
	for rows.Next() {
		var id, wsJSON, modStr string
		var steps int64
		if err := rows.Scan(&id, &wsJSON, &steps, &modStr); err != nil {
			continue
		}
		modTime := parseAgyTime(modStr)
		// Bump cursor key tag to v2 so previously imported v1 clump-chunks re-import cleanly with proper turn splitting.
		items = append(items, DiscoveredItem{
			SourceKind: "agy",
			SourceKey:  id + "@" + agyParserVersion,
			MtimeNs:    modTime.UnixNano(),
			ByteSize:   steps,
			Workspace:  extractFirstWorkspace(wsJSON),
		})
	}
	return items, rows.Err()
}

func (a *AgyAdapter) Parse(ctx context.Context, rootDir string, item DiscoveredItem) (*NormalizedSession, error) {
	convID := strings.TrimSuffix(item.SourceKey, "@"+agyParserVersion)
	summaryPath := filepath.Join(rootDir, "conversation_summaries.db")
	db, err := a.openRO(summaryPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	var title, preview, wsJSON, modStr, projectID, agentName string
	var stepCount int
	err = db.QueryRowContext(ctx, `SELECT title, preview, workspace_uris, step_count, last_modified_time, project_id, agent_name
		FROM conversation_summaries WHERE conversation_id = ?`, convID).
		Scan(&title, &preview, &wsJSON, &stepCount, &modStr, &projectID, &agentName)
	if err != nil {
		return nil, err
	}

	modTime := parseAgyTime(modStr)
	sess := &NormalizedSession{
		ThreadID:   convID,
		SourceKind: "agy",
		SourcePath: summaryPath + "#" + convID,
		Title:      strings.TrimSpace(title),
		Workspace:  extractFirstWorkspace(wsJSON),
		StartedAt:  modTime,
		UpdatedAt:  modTime,
		Metadata: map[string]any{
			"project_id":     projectID,
			"agent_name":     agentName,
			"step_count":     stepCount,
			"parser_version": agyParserVersion,
		},
	}

	// Strategy 1 (Primary & highest fidelity): parse per-conversation SQLite `conversations/<convID>.db`
	// directly from protobuf step payloads (user=14, assistant=15, agent_message=101, tool=132). This works even when FTS chunk_index=-1.
	convDBPath := filepath.Join(rootDir, "conversations", convID+".db")
	if _, statErr := os.Stat(convDBPath); statErr == nil {
		if turns, parentConvID, parseErr := a.parseConversationDB(ctx, convDBPath); parseErr == nil && len(turns) > 0 {
			sess.Turns = turns
			sess.SourcePath = convDBPath
			if parentConvID != "" {
				sess.Metadata["parent_conversation_id"] = parentConvID
			}
			a.ensureSessionTitle(sess, agentName)
			return sess, nil
		}
	}

	// Strategy 2 (FTS fallback with exact byte-offset splitting & chronological interleaving):
	// `conversations_fts` packs multiple steps into user_body & agent_body with JSON offset tables
	// `user_step_byte_offsets` & `agent_step_byte_offsets` (`[[stepIdx, byteOffset], ...]`).
	if turns, err := a.parseFTSChunks(ctx, db, convID); err == nil && len(turns) > 0 {
		sess.Turns = turns
		a.ensureSessionTitle(sess, agentName)
		return sess, nil
	}

	// Final fallback: preview snippet if no chunks or step DB exist.
	if p := strings.TrimSpace(preview); p != "" {
		sess.Turns = append(sess.Turns, Turn{
			Step: 1,
			Role: "user",
			Kind: pgstore.HGMessage,
			Body: p,
		})
	}
	a.ensureSessionTitle(sess, agentName)
	return sess, nil
}

func (a *AgyAdapter) ensureSessionTitle(sess *NormalizedSession, agentName string) {
	if sess == nil {
		return
	}
	if !store.IsMeaninglessSessionTitle(sess.Title) {
		sess.Title = store.FormatSessionDisplayTitle(sess.Title, sess.Workspace, "agy", agentName, "")
		return
	}
	for _, t := range sess.Turns {
		if t.Role == "user" && !t.IsMeta && strings.TrimSpace(t.Body) != "" {
			if derived := store.SummarizePromptTitle(t.Body, agentName, 72); derived != "" {
				sess.Title = derived
				return
			}
		}
	}
	var fallback string
	for _, t := range sess.Turns {
		if t.Role == "assistant" && strings.TrimSpace(t.Body) != "" {
			fallback = t.Body
			break
		}
	}
	if fallback == "" && len(sess.Turns) > 0 {
		fallback = sess.Turns[0].Body
	}
	sess.Title = store.FormatSessionDisplayTitle("", sess.Workspace, "agy", agentName, fallback)
}

// parseConversationDB decodes individual chronological steps from `conversations/<id>.db`.
func (a *AgyAdapter) parseConversationDB(ctx context.Context, dbPath string) ([]Turn, string, error) {
	cdb, err := a.openRO(dbPath)
	if err != nil {
		return nil, "", err
	}
	defer cdb.Close()

	rows, err := cdb.QueryContext(ctx, `SELECT idx, step_type, step_payload FROM steps WHERE step_type IN (14, 15, 101, 132) ORDER BY idx ASC`)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	var turns []Turn
	var parentConvID string
	stepSeq := 0
	for rows.Next() {
		var idx, stype int
		var payload []byte
		if err := rows.Scan(&idx, &stype, &payload); err != nil {
			continue
		}
		switch stype {
		case 14: // User message: field 19 -> subfield 2 (or 3.1)
			f19 := pbFirstField(payload, 19)
			txt := pbFirstString(f19, 2)
			if txt == "" {
				txt = pbFirstString(pbFirstField(f19, 3), 1)
			}
			txt = strings.TrimSpace(txt)
			if txt != "" {
				stepSeq++
				turns = append(turns, Turn{
					Step:   stepSeq,
					Role:   "user",
					Kind:   pgstore.HGMessage,
					Body:   txt,
					IsMeta: isControlPlaneMetaText(txt),
				})
			}

		case 101: // Agent/subagent message & hook event: field 114 -> (3=eventKind, 4.3=senderConvID, 4.4 / 2.10.1 / 1 = message content)
			txt, sender, ok := extractAgyAgentMessage(payload)
			if !ok {
				continue
			}
			if parentConvID == "" && sender != "" {
				parentConvID = sender
			}
			stepSeq++
			turns = append(turns, Turn{
				Step:   stepSeq,
				Role:   "user",
				Kind:   pgstore.HGMessage,
				Body:   txt,
				IsMeta: isControlPlaneMetaText(txt),
			})

		case 15: // Assistant response: field 20 -> subfield 1 (visible markdown response; skips 20.3 thinking)
			f20 := pbFirstField(payload, 20)
			txt := pbFirstString(f20, 1)
			if txt == "" {
				txt = pbFirstString(f20, 8)
			}
			txt = strings.TrimSpace(txt)
			if txt != "" {
				stepSeq++
				turns = append(turns, Turn{
					Step: stepSeq,
					Role: "assistant",
					Kind: pgstore.HGMessage,
					Body: txt,
				})
			}

		case 132: // Tool call + output: field 5.4 -> (1=callID, 2=toolName, 3=argsJSON); field 140.2.1 = tool output
			f5 := pbFirstField(payload, 5)
			f54 := pbFirstField(f5, 4)
			callID := pbFirstString(f54, 1)
			toolName := pbFirstString(f54, 2)
			argsJSON := pbFirstString(f54, 3)
			if toolName != "" {
				stepSeq++
				body := toolName
				if strings.TrimSpace(argsJSON) != "" {
					body += " " + truncateText(argsJSON, 400)
				}
				turns = append(turns, Turn{
					Step:     stepSeq,
					Role:     "tool_call",
					Kind:     pgstore.HGToolCall,
					CallID:   callID,
					ToolName: toolName,
					Body:     body,
				})
			}
			// Extract concise tool return if present in 140.2.1
			f140 := pbFirstField(payload, 140)
			outTxt := strings.TrimSpace(pbFirstString(pbFirstField(f140, 2), 1))
			if outTxt != "" {
				stepSeq++
				turns = append(turns, Turn{
					Step:   stepSeq,
					Role:   "tool_return",
					Kind:   pgstore.HGToolReturn,
					CallID: callID,
					Body:   truncateText(outTxt, 1200),
				})
			}
		}
	}
	return turns, parentConvID, rows.Err()
}

// extractAgyAgentMessage decodes step_type=101 inter-agent / subagent task briefs
// (field 114.3 == "agent_message") while ignoring SessionStart/PreInvocation hooks,
// cron wakeup ticks, background task_notification outputs, and board reminders.
func extractAgyAgentMessage(payload []byte) (text, sender string, ok bool) {
	f114 := pbFirstField(payload, 114)
	if len(f114) == 0 {
		return "", "", false
	}
	kind := strings.TrimSpace(pbFirstString(f114, 3))
	if kind != "agent_message" {
		return "", "", false
	}
	f4 := pbFirstField(f114, 4)
	sender = strings.TrimSpace(pbFirstString(f4, 3))
	if idx := strings.IndexByte(sender, '/'); idx > 0 {
		// Ignore self-task / cron notifications (`<convID>/task-<n>`).
		return "", "", false
	}
	txt := strings.TrimSpace(pbFirstString(f4, 4))
	if txt == "" {
		txt = strings.TrimSpace(pbFirstString(pbFirstField(pbFirstField(f114, 2), 10), 1))
	}
	if txt == "" {
		txt = store.UnwrapAgyMessageEnvelope(pbFirstString(f114, 1))
	}
	if txt == "" || strings.HasPrefix(txt, "[board] ") || isWakeupPromptText(txt) {
		return "", "", false
	}
	return txt, sender, true
}

type agyIndexedTurn struct {
	stepIdx int
	order   int
	role    string
	body    string
}

// parseFTSChunks splits conversations_fts chunks using their exact byte-offset tables and interleaves chronologically.
func (a *AgyAdapter) parseFTSChunks(ctx context.Context, db *sql.DB, convID string) ([]Turn, error) {
	// Check whether offset columns exist (full agy schema vs minimal test fixture schema).
	rows, err := db.QueryContext(ctx, `SELECT chunk_index, user_body, agent_body, user_step_byte_offsets, agent_step_byte_offsets
		FROM conversations_fts
		WHERE conversation_id = ? AND chunk_index >= 0
		ORDER BY chunk_index ASC`, convID)
	hasOffsets := err == nil
	if !hasOffsets {
		rows, err = db.QueryContext(ctx, `SELECT chunk_index, user_body, agent_body, '', ''
			FROM conversations_fts
			WHERE conversation_id = ?
			ORDER BY chunk_index ASC`, convID)
		if err != nil {
			return nil, err
		}
	}
	defer rows.Close()

	var collected []agyIndexedTurn
	seq := 0
	for rows.Next() {
		var cidx int
		var uBody, aBody string
		var uOffRaw, aOffRaw []byte
		if err := rows.Scan(&cidx, &uBody, &aBody, &uOffRaw, &aOffRaw); err != nil {
			continue
		}
		uSlices := sliceAgyBodyByOffsets(uBody, uOffRaw, cidx*1000)
		for _, sl := range uSlices {
			seq++
			collected = append(collected, agyIndexedTurn{stepIdx: sl.stepIdx, order: seq, role: "user", body: sl.body})
		}
		aSlices := sliceAgyBodyByOffsets(aBody, aOffRaw, cidx*1000+1)
		for _, sl := range aSlices {
			seq++
			collected = append(collected, agyIndexedTurn{stepIdx: sl.stepIdx, order: seq, role: "assistant", body: sl.body})
		}
	}
	sort.SliceStable(collected, func(i, j int) bool {
		if collected[i].stepIdx != collected[j].stepIdx {
			return collected[i].stepIdx < collected[j].stepIdx
		}
		return collected[i].order < collected[j].order
	})

	turns := make([]Turn, 0, len(collected))
	for i, ct := range collected {
		turns = append(turns, Turn{
			Step:   i + 1,
			Role:   ct.role,
			Kind:   pgstore.HGMessage,
			Body:   ct.body,
			IsMeta: ct.role == "user" && isControlPlaneMetaText(ct.body),
		})
	}
	return turns, rows.Err()
}

type offsetSlice struct {
	stepIdx int
	body    string
}

func sliceAgyBodyByOffsets(body string, rawOffsets []byte, fallbackStep int) []offsetSlice {
	if strings.TrimSpace(body) == "" {
		return nil
	}
	var pairs [][2]int
	if len(rawOffsets) > 2 && json.Unmarshal(rawOffsets, &pairs) == nil && len(pairs) > 0 {
		sort.SliceStable(pairs, func(i, j int) bool { return pairs[i][1] < pairs[j][1] })
		var out []offsetSlice
		for i, pair := range pairs {
			start := pair[1]
			end := len(body)
			if i+1 < len(pairs) && pairs[i+1][1] > start && pairs[i+1][1] <= len(body) {
				end = pairs[i+1][1]
			}
			if start < 0 || start >= len(body) || end <= start {
				continue
			}
			chunk := strings.TrimSpace(body[start:end])
			if chunk == "" {
				continue
			}
			out = append(out, offsetSlice{stepIdx: pair[0], body: chunk})
		}
		if len(out) > 0 {
			return out
		}
	}
	return []offsetSlice{{stepIdx: fallbackStep, body: strings.TrimSpace(body)}}
}

// Minimal zero-dependency protobuf wire-format helpers for Agy `conversations/*.db` step payloads.
func pbReadVarint(b []byte, i int) (uint64, int, bool) {
	var v uint64
	var shift uint
	for i < len(b) && shift < 64 {
		c := b[i]
		i++
		v |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			return v, i, true
		}
		shift += 7
	}
	return 0, i, false
}

func pbFirstField(buf []byte, target uint64) []byte {
	i := 0
	for i < len(buf) {
		tag, next, ok := pbReadVarint(buf, i)
		if !ok {
			return nil
		}
		i = next
		fnum := tag >> 3
		wt := tag & 7
		switch wt {
		case 0:
			_, next, ok = pbReadVarint(buf, i)
			if !ok {
				return nil
			}
			i = next
		case 1:
			if i+8 > len(buf) {
				return nil
			}
			i += 8
		case 5:
			if i+4 > len(buf) {
				return nil
			}
			i += 4
		case 2:
			ln, next, ok := pbReadVarint(buf, i)
			if !ok || next+int(ln) > len(buf) {
				return nil
			}
			sub := buf[next : next+int(ln)]
			i = next + int(ln)
			if fnum == target {
				return sub
			}
		default:
			return nil
		}
	}
	return nil
}

func pbFirstString(buf []byte, target uint64) string {
	raw := pbFirstField(buf, target)
	if len(raw) == 0 {
		return ""
	}
	return string(raw)
}

func parseAgyTime(raw string) time.Time {
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, raw); err == nil {
			return t
		}
	}
	return time.Now()
}

func extractFirstWorkspace(wsJSON string) string {
	var uris []string
	if json.Unmarshal([]byte(wsJSON), &uris) == nil && len(uris) > 0 {
		return strings.TrimPrefix(uris[0], "file://")
	}
	return strings.TrimSpace(wsJSON)
}
