package bot

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The owner's time zone is the one their phone or browser last reported with a message
// (owner_time_zones). A turn gives the time there, so that a bot gives them times in it.

// loadZone is the IANA zone name, or nil when there is none by that name. "Local" is the server's
// own, which says nothing of the owner.
func loadZone(name string) *time.Location {
	if name == "" || name == "Local" || len(name) > 64 {
		return nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil
	}
	return loc
}

// reportZone records the zone the owner sent a message from. One the server does not know is left
// out: the message matters more.
func reportZone(ctx context.Context, tx pgx.Tx, account int64, name string, now time.Time) error {
	if loadZone(name) == nil {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO owner_time_zones (account_id, time_zone, reported_at) VALUES ($1, $2, $3)
		ON CONFLICT (account_id) DO UPDATE SET time_zone = EXCLUDED.time_zone, reported_at = EXCLUDED.reported_at`, account, name, now)
	return err
}

// ownerZone is the zone the account's owner last reported, or nil when none is known.
func ownerZone(ctx context.Context, q querier, account int64) (*time.Location, error) {
	var name string
	err := q.QueryRow(ctx, `SELECT time_zone FROM owner_time_zones WHERE account_id = $1`, account).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return loadZone(name), nil
}

// timeNote tells a turn the time where the owner is and, when the home zone's clock differs, the
// time there, with an example of how to write times to the owner: bots follow it better than a rule.
// It says what the example is not for, as it is the last word on times that a turn reads: a message
// for someone else has one zone, and a command keeps its own format. With no zone known it says
// nothing. It changes every turn, so it is in the turn's part of the prompt, never in the shared
// rules (SharedRulesHash).
func (in PromptInput) timeNote() string {
	if in.OwnerZone == nil || in.Now.IsZero() {
		return ""
	}
	at := in.Now.In(in.OwnerZone)
	own := at.Format("3:04 PM MST")
	note := fmt.Sprintf("\nIt is now %s (%s, UTC%s) where the owner is", at.Format("Mon Jan 2, 2006, 3:04 PM MST"), in.OwnerZone, at.Format("-07:00"))
	example := fmt.Sprintf(". Write times to the owner as \"%s\"", own)
	if in.HomeZone != nil {
		home := in.Now.In(in.HomeZone)
		if _, offset := home.Zone(); offset != zoneOffset(at) {
			note += fmt.Sprintf(", and %s (%s) in the home zone", home.Format("Mon 3:04 PM MST"), in.HomeZone)
			example += fmt.Sprintf(", or, for the home and its guests, as \"%s (%s)\"", home.Format("3:04 PM MST"), own)
		}
	}
	return note + example + ". A message for someone else, a draft of one too, gives only the time where they or the place are. " +
		"Commands, schedules and files keep the format they need.\n"
}

// weekdayTime and dateTime are the times of the live facts, which are only in prompts: a page never shows them.
func weekdayTime(t time.Time, zone *time.Location) string {
	return t.In(zone).Format("Mon Jan 2, 3:04 PM MST")
}

func dateTime(t time.Time, zone *time.Location) string {
	return t.In(zone).Format("Jan 2, 3:04 PM MST")
}

func zoneOffset(t time.Time) int {
	_, offset := t.Zone()
	return offset
}
