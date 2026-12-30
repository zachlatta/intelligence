package web

import (
	"encoding/json"

	"github.com/zachlatta/intelligence/internal/schedule"
)

type scheduleActionReview struct {
	schedule.ActionSnapshot
	Title, Effect, Place, AskedBy string
}

func reviewScheduleAction(op string, before, proposed []byte) (*scheduleActionReview, error) {
	var r scheduleActionReview
	if err := json.Unmarshal(before, &r.ActionSnapshot); err != nil {
		return nil, err
	}
	var request struct{ AskedBy string }
	if err := json.Unmarshal(proposed, &request); err != nil {
		return nil, err
	}
	r.AskedBy = request.AskedBy
	r.Place = schedulePlace(r.Host, r.Repo)
	switch op {
	case "schedule_pause":
		r.Title, r.Effect = "Pause", "Stops future slots until you resume the schedule. Existing runs continue."
	case "schedule_resume":
		r.Title, r.Effect = "Resume", "Restarts the schedule at its next available slot."
	case "schedule_run":
		r.Title, r.Effect = "Run now", "Starts one extra run without moving the next slot. The overlap rule still applies."
	case "schedule_delete":
		r.Title, r.Effect = "Delete", "Deletes the schedule and its firing history. Its runs stay. This cannot be undone."
	}
	return &r, nil
}
