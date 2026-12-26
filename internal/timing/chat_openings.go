package timing

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ChatOpening is how long one opening of a bot's chat took, as the browser reported it. A time that
// never came is nil: ReadyMS, or else EndedMS, is always there.
type ChatOpening struct {
	At        time.Time
	AccountID int64
	Client    string
	ReportID  string // the browser's random id of its report; "" from an older page
	Opened    string
	Source    string
	Outcome   string
	ShownMS   *float64
	ReadyMS   *float64
	EndedMS   *float64
}

// RecordChatOpening stores o. A report that is stored already, sent again since its answer was lost, changes nothing.
func RecordChatOpening(ctx context.Context, db *pgxpool.Pool, o ChatOpening) error {
	_, err := db.Exec(ctx, `INSERT INTO bot_chat_openings (at, account_id, opened, source, outcome, shown_ms, ready_ms, ended_ms, client, report_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, nullif($10, '')::uuid)
		ON CONFLICT (account_id, report_id) DO NOTHING`,
		o.At, o.AccountID, o.Opened, o.Source, o.Outcome, o.ShownMS, o.ReadyMS, o.EndedMS, o.Client, o.ReportID)
	if err != nil {
		return fmt.Errorf("record chat opening: %w", err)
	}
	return nil
}
