package accounts

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"portexa/internal/storage"
)

type cachedFixedZone struct {
	loc   *time.Location
	label string
}

var (
	ianaLocationCache sync.Map // map[string]*time.Location
	fixedZoneCache    sync.Map // map[int]cachedFixedZone
)

func loadCachedLocation(name string) (*time.Location, error) {
	if cached, ok := ianaLocationCache.Load(name); ok {
		return cached.(*time.Location), nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, err
	}
	actual, _ := ianaLocationCache.LoadOrStore(name, loc)
	return actual.(*time.Location), nil
}

func cachedFixedLocation(offsetMinutes int) (*time.Location, string) {
	if cached, ok := fixedZoneCache.Load(offsetMinutes); ok {
		entry := cached.(cachedFixedZone)
		return entry.loc, entry.label
	}
	label := clockOffsetLabel(offsetMinutes)
	entry := cachedFixedZone{
		loc:   time.FixedZone(label, offsetMinutes*60),
		label: label,
	}
	actual, _ := fixedZoneCache.LoadOrStore(offsetMinutes, entry)
	res := actual.(cachedFixedZone)
	return res.loc, res.label
}

const dprimeTimePolicy = "dprime-us-dst-v1"
const dprimeTimeSource = "https://www.dooprimenews.com/service-updates/trading-schedule-update-us-daylight-saving-time-shift-and-all-souls-day"

var dprimeBroker = regexp.MustCompile(`(?i)^(?:d|doo) prime(?: (?:vanuatu|seychelles|mauritius) limited)?$`)
var dprimeServer = regexp.MustCompile(`(?i)^(?:dprime|dooprime)(?:vu|sc|mu)?-(?:live|demo)(?:[ -]?[0-9]{1,3})?$`)

const ecmarketsTimePolicy = "ecmarkets-us-dst-v1"
const ecmarketsTimeSource = "https://www.ecmarkets.com/help/trading-hours"

var ecmarketsBroker = regexp.MustCompile(`(?i)^ec\s*markets(?: (?:ltd\.?|limited))?$`)
var ecmarketsServer = regexp.MustCompile(`(?i)^ecmarkets(?:ltd)?-(?:mt[45]-)?(?:live|demo)[0-9]{0,3}$`)

type AutomaticTimeZone struct {
	Available        bool   `json:"available"`
	TimeZone         string `json:"time_zone"`
	Description      string `json:"description"`
	SourceURL        string `json:"source_url"`
	Source           string `json:"source"`
	Status           string `json:"status"`
	EvidenceCount    int    `json:"evidence_count"`
	EventWindowCount int    `json:"event_window_count"`
	RequiredEvents   int    `json:"required_events"`
	ObservedAtMS     *int64 `json:"observed_at_ms"`
	ExpiresAtMS      *int64 `json:"expires_at_ms"`
}

// Broker policy is a business calendar, not an inferred protocol timestamp.
// D Prime and EC Markets published platform clock follows US DST: UTC+2 / UTC+3.
func isDooTechnologyMT5(server storage.Server) bool {
	name := strings.TrimSpace(server.ServerName)
	return server.Protocol == "mt5" && strings.EqualFold(strings.TrimSpace(server.BrokerName), "Doo Technology Singapore Pte. Ltd.") &&
		(strings.EqualFold(name, "DooTechnology-Demo") || strings.EqualFold(name, "DooTechnology-Live"))
}

func automaticTimeRule(server storage.Server, now time.Time) (timeRuleEntry, bool) {
	broker := strings.TrimSpace(server.BrokerName)
	srv := strings.TrimSpace(server.ServerName)
	if (dprimeBroker.MatchString(broker) && dprimeServer.MatchString(srv)) || isDooTechnologyMT5(server) {
		return timeRuleEntry{FromUTCMS: now.UnixMilli(), Kind: "broker_us_dst", Zone: "America/New_York",
			PolicyID: dprimeTimePolicy, SourceRef: dprimeTimeSource}, true
	}
	if ecmarketsBroker.MatchString(broker) && ecmarketsServer.MatchString(srv) {
		return timeRuleEntry{FromUTCMS: now.UnixMilli(), Kind: "broker_us_dst", Zone: "America/New_York",
			PolicyID: ecmarketsTimePolicy, SourceRef: ecmarketsTimeSource}, true
	}
	return timeRuleEntry{}, false
}

func automaticTimeZone(server storage.Server, now time.Time) AutomaticTimeZone {
	entry, ok := automaticTimeRule(server, now)
	if !ok {
		return AutomaticTimeZone{}
	}
	_, label, err := serverLocation(entry, now)
	if err != nil {
		return AutomaticTimeZone{}
	}
	desc := "按官方交易规则，冬令时 UTC+2、夏令时 UTC+3，随美国夏令时自动切换。新平仓事件会继续校准当前时差。"
	return AutomaticTimeZone{Available: true, TimeZone: label,
		Description: desc, SourceURL: entry.SourceRef,
		Source: "official", Status: "learning", RequiredEvents: ClockRequiredEvents}
}

func serverLocation(entry timeRuleEntry, at time.Time) (*time.Location, string, error) {
	if entry.Kind == "observed_offset" && entry.PolicyID == "trade-events-v1" && entry.OffsetMinutes >= -720 && entry.OffsetMinutes <= 840 && entry.OffsetMinutes%15 == 0 {
		loc, label := cachedFixedLocation(entry.OffsetMinutes)
		return loc, label, nil
	}
	if entry.Kind == "iana" && entry.Zone != "Local" {
		zone, err := entry.loadLocation()
		if err == nil {
			return zone, entry.Zone, nil
		}
	}
	if entry.Kind == "broker_us_dst" && entry.Zone == "America/New_York" {
		newYork, err := entry.loadLocation()
		if err != nil {
			return nil, "", err
		}
		minutes := 120
		if at.In(newYork).IsDST() {
			minutes = 180
		}
		loc, label := cachedFixedLocation(minutes)
		return loc, label, nil
	}
	return nil, "", ErrServerTime
}

func (entry timeRuleEntry) loadLocation() (*time.Location, error) {
	if entry.location != nil {
		return entry.location, nil
	}
	return loadCachedLocation(entry.Zone)
}

func ensureAutomaticTime(tx *gorm.DB, server *storage.Server, now time.Time) error {
	var current *timeRuleEntry
	if server.ActiveTimeRulesetID != nil {
		var active serverTimeRule
		if err := tx.First(&active, "id = ? AND server_id = ?", *server.ActiveTimeRulesetID, server.ID).Error; err != nil {
			return err
		}
		if active.VerifiedAtMS != nil {
			var entries []timeRuleEntry
			if json.Unmarshal([]byte(active.RulesJSON), &entries) != nil || len(entries) != 1 || entries[0].Kind == "iana" {
				return nil // Explicit manual settings remain in force.
			}
			current = &entries[0]
		}
	}
	entry, available, err := preferredAutomaticTime(tx, *server, now)
	if err != nil {
		return err
	}
	if !available {
		return clearAutomaticTime(tx, server)
	}
	if current != nil && current.Kind == entry.Kind && current.PolicyID == entry.PolicyID && current.Zone == entry.Zone && current.OffsetMinutes == entry.OffsetMinutes {
		return nil
	}
	return appendTimeRule(tx, server, entry, entry.SourceRef, now.UnixMilli())
}

func clockOffsetLabel(minutes int) string {
	if minutes == 0 {
		return "UTC"
	}
	sign := "+"
	if minutes < 0 {
		sign, minutes = "-", -minutes
	}
	if minutes%60 == 0 {
		return fmt.Sprintf("UTC%s%d", sign, minutes/60)
	}
	return fmt.Sprintf("UTC%s%d:%02d", sign, minutes/60, minutes%60)
}

func clockState(tx *gorm.DB, serverID string) (storage.ClockCalibration, error) {
	var state storage.ClockCalibration
	err := tx.First(&state, "server_id = ?", serverID).Error
	if errors.Is(err, storage.ErrNotFound) {
		err = nil
	}
	return state, err
}

func freshClockState(state storage.ClockCalibration, server storage.Server, now time.Time) bool {
	return state.OffsetMinutes != nil && state.ObservedAtMS != nil && state.ExpiresAtMS != nil &&
		*state.ObservedAtMS <= now.UnixMilli() && now.UnixMilli() < *state.ExpiresAtMS &&
		sameOfficialClockPeriod(server, time.UnixMilli(*state.ObservedAtMS), now)
}

func preferredAutomaticTime(tx *gorm.DB, server storage.Server, now time.Time) (timeRuleEntry, bool, error) {
	state, err := clockState(tx, server.ID)
	if err != nil {
		return timeRuleEntry{}, false, err
	}
	if freshClockState(state, server, now) {
		if state.Status == "calibrated" {
			return timeRuleEntry{FromUTCMS: now.UnixMilli(), Kind: "observed_offset", OffsetMinutes: *state.OffsetMinutes,
				PolicyID: "trade-events-v1", SourceRef: "新平仓事件与两次采集的 UTC 时间窗口交叉校准"}, true, nil
		}
		// A new observed offset contradicts the official clock. Wait for enough
		// new evidence rather than continuing to publish a known disputed day.
		if official, ok := automaticTimeRule(server, now); ok {
			zone, _, err := serverLocation(official, now)
			if err != nil {
				return timeRuleEntry{}, false, err
			}
			_, seconds := now.In(zone).Zone()
			if seconds/60 != *state.OffsetMinutes {
				return timeRuleEntry{}, false, nil
			}
		}
	}
	entry, available := automaticTimeRule(server, now)
	return entry, available, nil
}

func measuredClockValid(tx *gorm.DB, server storage.Server, entry timeRuleEntry, now time.Time) (bool, error) {
	state, err := clockState(tx, server.ID)
	return err == nil && state.Status == "calibrated" && freshClockState(state, server, now) &&
		*state.OffsetMinutes == entry.OffsetMinutes, err
}

func clearAutomaticTime(tx *gorm.DB, server *storage.Server) error {
	if server.ActiveTimeRulesetID == nil {
		return nil
	}
	if err := tx.Model(server).Update("active_time_ruleset_id", nil).Error; err != nil {
		return err
	}
	server.ActiveTimeRulesetID = nil
	return tx.Model(&storage.Account{}).Where("server_id = ? AND removed_at_ms IS NULL", server.ID).Update("next_daily_sync_at_ms", 0).Error
}
