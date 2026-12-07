package accounts

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"portexa/internal/analytics"
	"portexa/internal/marketrest"
	"portexa/internal/storage"
)

var ErrAnalyticsChanged = errors.New("分析依据已更新，请刷新后重试")

type AnalyticsRequest struct {
	TradesOnly bool
	FromMS     int64
	ToMS       int64
	AccountID  string
	Unit       string
}

type AnalyticsReport struct {
	Result             analytics.Result   `json:"result"`
	Accounts           []analytics.Result `json:"accounts"`
	Events             []analytics.Event  `json:"events"`
	Transfers          []analytics.Event  `json:"unmatched_transfers"`
	RequestedFromMS    int64              `json:"requested_from_ms"`
	RequestedToMS      int64              `json:"requested_to_ms"`
	GeneratedAtMS      int64              `json:"generated_at_ms"`
	SourceRevision     int64              `json:"source_revision"`
	CalculationVersion string             `json:"calculation_version"`
	Method             string             `json:"method"`
	Timezone           string             `json:"timezone"`
	SamplingMS         int64              `json:"sampling_ms"`
	PendingAccounts    int                `json:"pending_accounts"`
	ExcludedAccounts   int                `json:"excluded_accounts"`
	EventsTruncated    bool               `json:"events_truncated"`
	Stale              bool               `json:"stale"`
}

type analyticsCacheKey struct {
	store         *storage.Store
	revision      int64
	fromMS        int64
	toMS          int64
	accountID     string
	unit          string
	tradesOnly    bool
	nearNowBucket int64
}

type analyticsCacheEntry struct {
	key           analyticsCacheKey
	snapshotTag   string
	report        AnalyticsReport
	cutoff        int64
	freshnessMS   int64
	checkedMinute int64
	restAccounts  []storage.Account
	lastUsed      int64
}

const analyticsCacheMaxEntries = 64

type analyticsLRUCache struct {
	mu      sync.Mutex
	entries map[analyticsCacheKey]*analyticsCacheEntry
	clock   atomic.Int64
}

var analyticsResultCache = &analyticsLRUCache{
	entries: make(map[analyticsCacheKey]*analyticsCacheEntry, analyticsCacheMaxEntries),
}

func (c *analyticsLRUCache) get(key analyticsCacheKey) (*analyticsCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if ok {
		entry.lastUsed = c.clock.Add(1)
	}
	return entry, ok
}

func (c *analyticsLRUCache) put(entry *analyticsCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry.lastUsed = c.clock.Add(1)
	if _, exists := c.entries[entry.key]; !exists && len(c.entries) >= analyticsCacheMaxEntries {
		var oldestKey analyticsCacheKey
		var oldestTick int64
		first := true
		for k, v := range c.entries {
			if first || v.lastUsed < oldestTick {
				first = false
				oldestKey = k
				oldestTick = v.lastUsed
			}
		}
		delete(c.entries, oldestKey)
	}
	c.entries[entry.key] = entry
}

type analyticsFlightCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	entry   *analyticsCacheEntry
	err     error
}

type analyticsFlightGroup struct {
	mu    sync.Mutex
	calls map[analyticsCacheKey]*analyticsFlightCall
}

var analyticsFlight = &analyticsFlightGroup{
	calls: make(map[analyticsCacheKey]*analyticsFlightCall),
}

func (g *analyticsFlightGroup) do(ctx context.Context, key analyticsCacheKey, fn func(context.Context) (*analyticsCacheEntry, error)) (*analyticsCacheEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if call, ok := g.calls[key]; ok {
		call.waiters++
		g.mu.Unlock()
		return g.await(ctx, key, call)
	}
	workCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	call := &analyticsFlightCall{
		done:    make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
	}
	g.calls[key] = call
	g.mu.Unlock()

	go func() {
		defer cancel()
		entry, err := fn(workCtx)
		call.entry, call.err = entry, err
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		close(call.done)
	}()

	return g.await(ctx, key, call)
}

func (g *analyticsFlightGroup) await(ctx context.Context, key analyticsCacheKey, call *analyticsFlightCall) (*analyticsCacheEntry, error) {
	select {
	case <-call.done:
		return call.entry, call.err
	case <-ctx.Done():
		g.mu.Lock()
		call.waiters--
		if call.waiters <= 0 {
			call.cancel()
		}
		g.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (s *Service) validateAnalyticsAt(input AnalyticsRequest, now int64) (AnalyticsRequest, error) {
	if input.FromMS <= 0 || input.ToMS <= input.FromMS || input.ToMS-input.FromMS > analytics.MaxRange || input.ToMS > now+analytics.Minute ||
		(input.Unit != "USD" && input.Unit != "native") || input.AccountID == "" && input.Unit != "USD" {
		return input, &InputError{"分析时间范围或单位无效，最多查询90天"}
	}
	input.FromMS = (input.FromMS + analytics.Minute - 1) / analytics.Minute * analytics.Minute
	input.ToMS = min(input.ToMS, now) / analytics.Minute * analytics.Minute
	if input.ToMS-input.FromMS < analytics.Minute {
		return input, &InputError{"分析区间至少需要两个相邻分钟时点"}
	}
	return input, nil
}

func analyticsSnapshotTagForAccounts(ctx context.Context, tx *gorm.DB, list []storage.Account, input AnalyticsRequest, nowMS int64) (string, error) {
	if len(list) == 0 {
		return "", nil
	}
	padding := (marketrest.Interval + marketrest.Grace).Milliseconds()
	snapFrom := max(0, input.FromMS-padding)
	snapLimit := min(input.ToMS+padding, nowMS)
	var b strings.Builder
	b.Grow(len(list) * 64)
	for _, acc := range list {
		var row struct {
			Cnt    int64
			MaxMS  int64
			LastID string
		}
		if err := tx.WithContext(ctx).Raw(`SELECT COUNT(*) AS cnt,
			COALESCE(MAX(observed_to_ms), 0) AS max_ms,
			COALESCE((SELECT id FROM account_snapshots s2 WHERE s2.account_id=? AND s2.observed_to_ms<=? ORDER BY s2.observed_to_ms DESC, s2.id DESC LIMIT 1), '') AS last_id
			FROM account_snapshots WHERE account_id=? AND observed_to_ms>=? AND observed_to_ms<=?`,
			acc.ID, snapLimit, acc.ID, snapFrom, snapLimit).Scan(&row).Error; err != nil {
			return "", err
		}
		b.WriteString(acc.ID)
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(acc.RestBlockedUntilMS, 10))
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(row.Cnt, 10))
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(row.MaxMS, 10))
		b.WriteByte(':')
		b.WriteString(row.LastID)
		b.WriteByte('|')
	}
	return b.String(), nil
}

func analyticsAccountQuery(tx *gorm.DB, input AnalyticsRequest) *gorm.DB {
	query := tx.Order("id")
	if input.AccountID != "" {
		return query.Where("id=?", input.AccountID)
	}
	return query.Where("created_at_ms<? AND (removed_at_ms IS NULL OR removed_at_ms>=?)", input.ToMS, input.FromMS)
}

func (s *Service) finalizeCachedAnalytics(ctx context.Context, entry *analyticsCacheEntry, requested AnalyticsRequest, nowTime time.Time) (AnalyticsReport, error) {
	nowMS := nowTime.UnixMilli()
	view := entry.report
	view.RequestedFromMS = requested.FromMS
	view.RequestedToMS = requested.ToMS
	view.GeneratedAtMS = nowMS
	freshnessMS := entry.freshnessMS
	if nowMS/analytics.Minute != entry.checkedMinute && len(entry.restAccounts) > 0 {
		allRest := true
		for _, acc := range entry.restAccounts {
			stable, err := restCurrentlyStable(s.Store.Read.WithContext(ctx), acc, nowTime)
			if err != nil {
				return view, err
			}
			allRest = allRest && stable
			if !allRest {
				break
			}
		}
		if allRest {
			freshnessMS = (marketrest.HistoryInterval + marketrest.Grace).Milliseconds()
		} else {
			freshnessMS = (10 * time.Minute).Milliseconds()
		}
	}
	view.Stale = entry.cutoff < nowMS-freshnessMS
	return view, nil
}

func (s *Service) Analytics(ctx context.Context, requested AnalyticsRequest) (AnalyticsReport, error) {
	nowTime := s.Now()
	nowMS := nowTime.UnixMilli()
	view := AnalyticsReport{Accounts: []analytics.Result{}, Events: []analytics.Event{}, Transfers: []analytics.Event{},
		RequestedFromMS: requested.FromMS, RequestedToMS: requested.ToMS, GeneratedAtMS: nowMS,
		CalculationVersion: analytics.Version, Method: "linked_modified_dietz", Timezone: "Asia/Shanghai", SamplingMS: analytics.Minute}
	if err := ctx.Err(); err != nil {
		return view, err
	}
	input, err := s.validateAnalyticsAt(requested, nowMS)
	if err != nil {
		return view, err
	}
	padding := (marketrest.Interval + marketrest.Grace).Milliseconds()
	var nearNowBucket int64
	if input.ToMS+padding >= nowMS {
		nearNowBucket = nowMS / analytics.Minute
	}

	rev, err := analyticsRevision(s.Store.Read.WithContext(ctx))
	if err != nil {
		return view, err
	}
	key := analyticsCacheKey{
		store:         s.Store,
		revision:      rev,
		fromMS:        input.FromMS,
		toMS:          input.ToMS,
		accountID:     input.AccountID,
		unit:          input.Unit,
		tradesOnly:    input.TradesOnly,
		nearNowBucket: nearNowBucket,
	}
	if cached, ok := analyticsResultCache.get(key); ok {
		var list []storage.Account
		if err := analyticsAccountQuery(s.Store.Read.WithContext(ctx), input).Select("id,rest_blocked_until_ms").Find(&list).Error; err == nil {
			if tag, err := analyticsSnapshotTagForAccounts(ctx, s.Store.Read, list, input, nowMS); err == nil && tag == cached.snapshotTag {
				return s.finalizeCachedAnalytics(ctx, cached, requested, nowTime)
			}
		}
	}

	entry, err := analyticsFlight.do(ctx, key, func(workCtx context.Context) (*analyticsCacheEntry, error) {
		return s.computeAnalytics(workCtx, requested, input, nowTime, nearNowBucket)
	})
	if err != nil {
		return view, err
	}
	return s.finalizeCachedAnalytics(ctx, entry, requested, nowTime)
}

func (s *Service) computeAnalytics(ctx context.Context, requested, input AnalyticsRequest, nowTime time.Time, nearNowBucket int64) (*analyticsCacheEntry, error) {
	nowMS := nowTime.UnixMilli()
	view := AnalyticsReport{Accounts: []analytics.Result{}, Events: []analytics.Event{}, Transfers: []analytics.Event{},
		RequestedFromMS: requested.FromMS, RequestedToMS: requested.ToMS, GeneratedAtMS: nowMS,
		CalculationVersion: analytics.Version, Method: "linked_modified_dietz", Timezone: "Asia/Shanghai", SamplingMS: analytics.Minute}

	var (
		cutoff       int64
		portfolio    *analyticsPortfolio
		freshnessMS  int64
		restAccounts []storage.Account
		snapshotTag  string
	)
	err := s.Store.Read.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		view.SourceRevision, err = analyticsRevision(tx)
		if err != nil {
			return err
		}
		var list []storage.Account
		if err := analyticsAccountQuery(tx, input).Find(&list).Error; err != nil {
			return err
		}
		if input.AccountID != "" && len(list) == 0 {
			return storage.ErrNotFound
		}
		snapshotTag, err = analyticsSnapshotTagForAccounts(ctx, tx, list, input, nowMS)
		if err != nil {
			return err
		}
		sources := make([]*analyticsSource, 0, len(list))
		cutoff = input.ToMS
		readOrders := 0
		for _, account := range list {
			source, err := s.analyticsSourceTx(ctx, tx, account, input, nowMS)
			if err != nil {
				return err
			}
			sources = append(sources, source)
			readOrders += source.readOrders
			if readOrders > 200_000 {
				return &InputError{"分析区间交易过多，请缩短时间范围"}
			}
			if input.AccountID != "" || account.USDScale != nil && account.IncludedAtMS != nil &&
				(account.RemovedAtMS == nil || *account.RemovedAtMS >= input.ToMS) {
				if source.cutoff >= input.FromMS+analytics.Minute {
					cutoff = min(cutoff, source.cutoff)
				}
			}
		}
		portfolio = newAnalyticsPortfolio(input.FromMS, cutoff)
		for _, source := range sources {
			if err := s.analyticsSamples(ctx, tx, source, input.FromMS, cutoff, input.Unit, nowMS); err != nil {
				return err
			}
			result, err := analytics.Calculate(ctx, source.input, input.AccountID != "")
			if err != nil {
				return err
			}
			if input.AccountID != "" {
				view.Result = result
			} else {
				view.Accounts = append(view.Accounts, result)
				if source.account.USDScale == nil {
					view.ExcludedAccounts++
				} else if source.account.IncludedAtMS == nil {
					view.PendingAccounts++
				} else {
					if err := s.addAnalyticsPortfolio(ctx, tx, portfolio, source); err != nil {
						return err
					}
				}
			}
			for _, event := range source.input.Events {
				if event.TimeMS < input.FromMS || event.TimeMS >= cutoff || event.Trading() || event.Kind == "credit" {
					continue
				}
				if len(view.Events) < 200 {
					view.Events = append(view.Events, event)
				} else {
					view.EventsTruncated = true
				}
			}
			source.input.Samples, source.input.Coverage = nil, nil
		}
		if input.AccountID == "" {
			if err := s.finishAnalyticsPortfolio(ctx, tx, portfolio, sources, &view); err != nil {
				return err
			}
		}
		freshness := 10 * time.Minute
		allRest, required := true, 0
		for _, source := range sources {
			if input.AccountID == "" && (source.account.USDScale == nil || source.account.IncludedAtMS == nil) {
				continue
			}
			required++
			restAccounts = append(restAccounts, source.account)
			stable, err := restCurrentlyStable(tx, source.account, nowTime)
			if err != nil {
				return err
			}
			allRest = allRest && stable
		}
		if required > 0 && allRest {
			freshness = marketrest.HistoryInterval + marketrest.Grace
		}
		freshnessMS = freshness.Milliseconds()
		return nil
	}, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}

	if input.AccountID == "" {
		view.Result, err = analytics.Calculate(ctx, portfolio.input, true)
		if err != nil {
			return nil, err
		}
	}
	view.Stale = cutoff < view.GeneratedAtMS-freshnessMS
	sort.SliceStable(view.Accounts, func(i, j int) bool {
		a, b := view.Accounts[i].Metrics.ReturnPct.Value, view.Accounts[j].Metrics.ReturnPct.Value
		if a == nil {
			return false
		}
		if b == nil {
			return true
		}
		return a.GreaterThan(*b)
	})
	sort.Slice(view.Events, func(i, j int) bool { return view.Events[i].TimeMS < view.Events[j].TimeMS })

	entry := &analyticsCacheEntry{
		key: analyticsCacheKey{
			store:         s.Store,
			revision:      view.SourceRevision,
			fromMS:        input.FromMS,
			toMS:          input.ToMS,
			accountID:     input.AccountID,
			unit:          input.Unit,
			tradesOnly:    input.TradesOnly,
			nearNowBucket: nearNowBucket,
		},
		snapshotTag:   snapshotTag,
		report:        view,
		cutoff:        cutoff,
		freshnessMS:   freshnessMS,
		checkedMinute: nowMS / analytics.Minute,
		restAccounts:  restAccounts,
	}
	analyticsResultCache.put(entry)
	return entry, nil
}

type AnalyticsActivity struct {
	Items    []analytics.Event `json:"items"`
	Total    int               `json:"total"`
	Offset   int               `json:"offset"`
	Currency string            `json:"currency"`
}

func (s *Service) AnalyticsActivity(ctx context.Context, requested AnalyticsRequest, offset int) (AnalyticsActivity, error) {
	nowMS := s.Now().UnixMilli()
	view := AnalyticsActivity{Items: []analytics.Event{}, Offset: offset, Currency: "USD"}
	input, err := s.validateAnalyticsAt(requested, nowMS)
	if err != nil {
		return view, err
	}
	if input.ToMS-input.FromMS > 24*60*analytics.Minute || offset < 0 || offset > 200_000 {
		return view, &InputError{"明细查询限一天，分页参数无效"}
	}
	all := []analytics.Event{}
	err = s.Store.Read.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := analyticsRevision(tx); err != nil {
			return err
		}
		var list []storage.Account
		query := tx.Order("id")
		if input.AccountID != "" {
			query = query.Where("id=?", input.AccountID)
		} else {
			query = query.Where("usd_scale IS NOT NULL AND included_at_ms<?", input.ToMS)
		}
		if err := query.Find(&list).Error; err != nil {
			return err
		}
		if input.AccountID != "" && len(list) == 0 {
			return storage.ErrNotFound
		}
		for _, account := range list {
			source, err := s.analyticsSourceTx(ctx, tx, account, input, nowMS)
			if err != nil {
				return err
			}
			view.Currency = source.input.Currency
			for _, event := range source.input.Events {
				if input.TradesOnly && !event.Trading() {
					continue
				}
				if event.TimeMS >= input.FromMS && event.TimeMS < input.ToMS && (input.AccountID != "" || analyticsMember(account, event.TimeMS)) {
					all = append(all, event)
				}
			}
		}
		return nil
	}, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return view, err
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].TimeMS != all[j].TimeMS {
			return all[i].TimeMS < all[j].TimeMS
		}
		if all[i].AccountID != all[j].AccountID {
			return all[i].AccountID < all[j].AccountID
		}
		return all[i].Ticket < all[j].Ticket
	})
	view.Total = len(all)
	view.Items = all[min(offset, len(all)):min(offset+50, len(all))]
	return view, nil
}
