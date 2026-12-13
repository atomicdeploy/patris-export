package backup

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type ScheduleSlot struct {
	Day        string `json:"day"`
	Week       string `json:"week"`
	Month      string `json:"month"`
	Year       string `json:"year"`
	WeeklyFull bool   `json:"weekly_full"`
}

func NewScheduleSlot(now time.Time, weeklyFull bool) ScheduleSlot {
	year, week := now.ISOWeek()
	return ScheduleSlot{now.Format("2006-01-02"), fmt.Sprintf("%04d-W%02d", year, week), now.Format("2006-01"), now.Format("2006"), weeklyFull}
}

func (slot ScheduleSlot) valid() bool {
	date, err := time.Parse("2006-01-02", slot.Day)
	return err == nil && slot == NewScheduleSlot(date, slot.WeeklyFull)
}

type scheduleReceipt struct {
	Slot      ScheduleSlot `json:"slot"`
	Source    string       `json:"source_identity"`
	Revision  string       `json:"revision"`
	Full      bool         `json:"full_checkpoint"`
	FullMonth string       `json:"last_full_month"`
	FullWeek  string       `json:"last_full_week"`
}

func schedulePath(scope string, r *scheduleReceipt) string {
	return "schedule/" + scope + "/" + r.Source + "/" + r.Slot.Day + ".json"
}

func (s *Store) plan(scope, source string, slot *ScheduleSlot) (*scheduleReceipt, error) {
	if slot == nil {
		return nil, nil
	}
	plan := &scheduleReceipt{Slot: *slot, Source: source}
	dir := filepath.Join(s.dir, "schedule", scope, source)
	files, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for i := len(files) - 1; i >= 0; i-- {
		file := files[i]
		day, ok := strings.CutSuffix(file.Name(), ".json")
		if !ok || day > slot.Day {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, file.Name()))
		if err != nil {
			return nil, err
		}
		var prior scheduleReceipt
		if err := json.Unmarshal(data, &prior); err != nil {
			return nil, err
		}
		if prior.Slot.Day != day || prior.Source != source || !prior.Slot.valid() || !revisionID.MatchString(prior.Revision) {
			return nil, fmt.Errorf("invalid backup schedule receipt")
		}
		if day == slot.Day && (!slot.WeeklyFull || prior.FullWeek == slot.Week) {
			return &prior, nil
		}
		plan.FullMonth, plan.FullWeek = prior.FullMonth, prior.FullWeek
		break
	}
	plan.Full = plan.FullMonth != slot.Month || (slot.WeeklyFull && plan.FullWeek != slot.Week)
	if plan.Full {
		plan.FullMonth, plan.FullWeek = slot.Month, slot.Week
	}
	return plan, nil
}
