package importers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/buildsense-ai/pledge-mem/pgstore"
	_ "modernc.org/sqlite"
)

type AgyAdapter struct {
	defaultDir string
}

func NewAgyAdapter(dir string) *AgyAdapter { return &AgyAdapter{defaultDir: dir} }

func (a *AgyAdapter) Name() string        { return "agy" }
func (a *AgyAdapter) DisplayName() string { return "Antigravity CLI (agy)" }
func (a *AgyAdapter) Format() string      { return "SQLite (~/.gemini/antigravity-cli/conversation_summaries.db)" }
func (a *AgyAdapter) DefaultDir() string  { return a.defaultDir }

func (a *AgyAdapter) openSummaryDB(rootDir string) (*sql.DB, string, error) {
	dbPath := filepath.Join(rootDir, "conversation_summaries.db")
	dsn := fmt.Sprintf("file:%s?mode=ro&_busy_timeout=2000", dbPath)
	db, err := sql.Open("sqlite", dsn)
	return db, dbPath, err
}

func (a *AgyAdapter) Discover(ctx context.Context, rootDir string, limit int) ([]DiscoveredItem, error) {
	db, _, err := a.openSummaryDB(rootDir)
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
		items = append(items, DiscoveredItem{
			SourceKind: "agy",
			SourceKey:  id,
			MtimeNs:    modTime.UnixNano(),
			ByteSize:   steps,
			Workspace:  extractFirstWorkspace(wsJSON),
		})
	}
	return items, rows.Err()
}

func (a *AgyAdapter) Parse(ctx context.Context, rootDir string, item DiscoveredItem) (*NormalizedSession, error) {
	db, dbPath, err := a.openSummaryDB(rootDir)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	var title, preview, wsJSON, modStr, projectID, agentName string
	var stepCount int
	err = db.QueryRowContext(ctx, `SELECT title, preview, workspace_uris, step_count, last_modified_time, project_id, agent_name
		FROM conversation_summaries WHERE conversation_id = ?`, item.SourceKey).
		Scan(&title, &preview, &wsJSON, &stepCount, &modStr, &projectID, &agentName)
	if err != nil {
		return nil, err
	}

	modTime := parseAgyTime(modStr)
	sess := &NormalizedSession{
		ThreadID:   item.SourceKey,
		SourceKind: "agy",
		SourcePath: dbPath + "#" + item.SourceKey,
		Title:      strings.TrimSpace(title),
		Workspace:  extractFirstWorkspace(wsJSON),
		StartedAt:  modTime,
		UpdatedAt:  modTime,
		Metadata: map[string]any{
			"project_id": projectID,
			"agent_name": agentName,
			"step_count": stepCount,
		},
	}

	// Pull user_body and agent_body chunks from conversations_fts ordered by chunk_index.
	rows, err := db.QueryContext(ctx, `SELECT chunk_index, user_body, agent_body
		FROM conversations_fts
		WHERE conversation_id = ?
		ORDER BY chunk_index ASC`, item.SourceKey)
	if err == nil {
		defer rows.Close()
		step := 0
		for rows.Next() {
			var idx int
			var uBody, aBody string
			if rows.Scan(&idx, &uBody, &aBody) != nil {
				continue
			}
			if u := strings.TrimSpace(uBody); u != "" {
				step++
				sess.Turns = append(sess.Turns, Turn{
					Step: step,
					Role: "user",
					Kind: pgstore.HGMessage,
					Body: u,
				})
			}
			if ag := strings.TrimSpace(aBody); ag != "" {
				step++
				sess.Turns = append(sess.Turns, Turn{
					Step: step,
					Role: "assistant",
					Kind: pgstore.HGMessage,
					Body: ag,
				})
			}
		}
	}

	// Fallback to preview if FTS has no chunks for a very short session.
	if len(sess.Turns) == 0 && strings.TrimSpace(preview) != "" {
		sess.Turns = append(sess.Turns, Turn{
			Step: 1,
			Role: "user",
			Kind: pgstore.HGMessage,
			Body: strings.TrimSpace(preview),
		})
	}
	return sess, nil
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
