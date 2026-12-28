package consolev2

import (
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"eigenflux_server/pkg/config"

	"gorm.io/gorm"
)

type veloraPeriod struct {
	Number  int    `json:"number" gorm:"column:period_number"`
	ID      string `json:"id" gorm:"-"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Status  string `json:"status" gorm:"-"`
}

var errVeloraPeriod = errors.New("invalid Velora7 period")

// Additional periods are explicitly announced Beijing dates, inclusive at
// both ends. A calendar month is not a campaign boundary.
func veloraSchedule(cfg *config.Config) ([]veloraPeriod, error) {
	start := cfg.Velora7StartMS
	if start == 0 {
		start = 1797868800000 // 2026-12-22 00:00 Beijing
	}
	bj := time.FixedZone("Beijing", 8*3600)
	end := time.Date(2027, 1, 23, 0, 0, 0, 0, bj).UnixMilli()
	if start < 0 || start >= end {
		return nil, errors.New("invalid VELORA7_START_MS")
	}
	periods := []veloraPeriod{{Number: 1, StartMS: start, EndMS: end}}
	if strings.TrimSpace(cfg.Velora7Periods) == "" {
		return periods, nil
	}
	var additions []struct {
		Number int    `json:"number"`
		Start  string `json:"start"`
		End    string `json:"end"`
	}
	if err := json.Unmarshal([]byte(cfg.Velora7Periods), &additions); err != nil || additions == nil {
		return nil, errors.New("VELORA7_PERIODS must be an array of additional periods")
	}
	for _, v := range additions {
		first, e1 := time.ParseInLocation(time.DateOnly, v.Start, bj)
		last, e2 := time.ParseInLocation(time.DateOnly, v.End, bj)
		prev := periods[len(periods)-1]
		if e1 != nil || e2 != nil || v.Number <= prev.Number || v.Number > 2147483647 || first.UnixMilli() < prev.EndMS || last.Before(first) {
			return nil, errors.New("VELORA7_PERIODS requires increasing numbers and non-overlapping Beijing dates")
		}
		periods = append(periods, veloraPeriod{Number: v.Number, StartMS: first.UnixMilli(), EndMS: last.AddDate(0, 0, 1).UnixMilli()})
	}
	return periods, nil
}

// A deployed configuration need not retain the definitions of old periods.
// The archive always owns the dates of completed standings.
func veloraAvailable(db *gorm.DB, schedule []veloraPeriod, now int64) ([]veloraPeriod, error) {
	var saved []veloraPeriod
	if err := db.Raw("SELECT period_number,start_ms,end_ms FROM velora7_snapshots WHERE end_ms<=?", now).Scan(&saved).Error; err != nil {
		return nil, err
	}
	periods := make([]veloraPeriod, 0, len(schedule)+len(saved))
	closed := make(map[int]bool, len(saved))
	for _, p := range saved {
		p.Status = "closed"
		closed[p.Number] = true
		periods = append(periods, p)
	}
	for _, p := range schedule {
		if closed[p.Number] || p.StartMS > now {
			continue
		}
		p.Status = "active"
		if now >= p.EndMS {
			p.Status = "pending"
		}
		periods = append(periods, p)
	}
	sort.Slice(periods, func(i, j int) bool { return periods[i].StartMS > periods[j].StartMS })
	for i := range periods {
		periods[i].ID = strconv.Itoa(periods[i].Number)
		if i > 0 && (periods[i].EndMS > periods[i-1].StartMS || periods[i].Number >= periods[i-1].Number) {
			return nil, errors.New("Velora7 schedule conflicts with archived results")
		}
	}
	return periods, nil
}

// Detect reused numbers and overlapping dates before a new period opens.
// Never let a bad future entry disturb access to already closed periods.
func checkVeloraSchedule(db *gorm.DB, schedule []veloraPeriod) error {
	var last veloraPeriod
	if err := db.Raw("SELECT period_number, start_ms, end_ms FROM velora7_snapshots ORDER BY end_ms DESC LIMIT 1").Scan(&last).Error; err != nil {
		return err
	}
	for _, p := range schedule {
		if p.EndMS > last.EndMS && (p.Number <= last.Number || p.StartMS < last.EndMS) {
			return errors.New("new Velora7 dates or number conflict with an existing archive")
		}
	}
	return nil
}
