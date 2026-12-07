package accounts

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"portexa/internal/analytics"
	"portexa/internal/storage"
)

type TransferInput struct {
	OutAccountID string `json:"out_account_id"`
	OutTicket    int64  `json:"out_ticket"`
	OutRevision  int64  `json:"out_revision"`
	InAccountID  string `json:"in_account_id"`
	InTicket     int64  `json:"in_ticket"`
	InRevision   int64  `json:"in_revision"`
	Reason       string `json:"reason"`
}

type transferEvidence struct {
	event        analytics.Event
	key, ruleset string
}

type transferEndpointKey struct {
	accountID string
	ticket    int64
	revision  int64
}

func batchTransferEndpoints(ctx context.Context, tx *gorm.DB, sources map[string]*analyticsSource, matches []storage.TransferMatch) (map[transferEndpointKey]*transferEvidence, error) {
	result := make(map[transferEndpointKey]*transferEvidence, len(matches)*2)
	if len(matches) == 0 {
		return result, nil
	}
	byAccount := make(map[string]map[int64]map[int64]bool)
	addReq := func(accountID string, ticket, revision int64) {
		tickets := byAccount[accountID]
		if tickets == nil {
			tickets = map[int64]map[int64]bool{}
			byAccount[accountID] = tickets
		}
		revs := tickets[ticket]
		if revs == nil {
			revs = map[int64]bool{}
			tickets[ticket] = revs
		}
		revs[revision] = true
	}
	for _, match := range matches {
		addReq(match.OutAccountID, match.OutTicket, match.OutRevision)
		addReq(match.InAccountID, match.InTicket, match.InRevision)
	}
	type serverDayKey struct {
		serverID string
		day      int64
	}
	fallbackEntries := map[serverDayKey][]timeRuleEntry{}
	const chunkSize = 500
	for accountID, ticketRevs := range byAccount {
		source := sources[accountID]
		if source == nil || source.account.USDScale == nil || source.server.ActiveTimeRulesetID == nil {
			continue
		}
		tickets := make([]int64, 0, len(ticketRevs))
		for ticket := range ticketRevs {
			tickets = append(tickets, ticket)
		}
		for start := 0; start < len(tickets); start += chunkSize {
			batch := tickets[start:min(start+chunkSize, len(tickets))]
			var orders []analyticsOrder
			err := withClassification(currentHistory(tx.WithContext(ctx), accountID)).
				Where("o.ticket IN ? AND o.command=6 AND o.unit_revision=?", batch, source.account.UnitRevision).
				Select("o.*,c.category AS manual_category,c.based_trade_revision AS manual_based_revision,c.revision AS manual_revision").
				Scan(&orders).Error
			if err != nil {
				return nil, err
			}
			for _, order := range orders {
				revs := ticketRevs[order.Ticket]
				if !revs[order.Revision] {
					continue
				}
				var category, key string
				if order.ManualCategory != nil && order.ManualBasedRevision != nil && *order.ManualBasedRevision == order.Revision {
					category = *order.ManualCategory
					key = fmt.Sprintf("manual:%d", *order.ManualRevision)
				} else {
					var version string
					category, _, version = currentAutomaticFundResult(order.HistoryOrder)
					if category == "" {
						continue
					}
					key = "automatic:" + version
				}
				if category != "transfer_in" && category != "transfer_out" {
					continue
				}
				stamp, ok := historyOrderUTC(order.HistoryOrder, source.entries)
				if !ok {
					wall := int64(order.EventTimeWall) * 1000
					const margin = int64(14 * time.Hour / time.Millisecond)
					dayKey := serverDayKey{serverID: source.server.ID, day: wall / (24 * 3600 * 1000)}
					entries, cached := fallbackEntries[dayKey]
					if !cached {
						dayStart := dayKey.day * 24 * 3600 * 1000
						var err error
						entries, _, err = historicalTimeEntries(ctx, tx, source.server, max(0, dayStart-margin), dayStart+24*3600*1000+margin)
						if err != nil {
							return nil, err
						}
						fallbackEntries[dayKey] = entries
					}
					stamp, ok = historyOrderUTC(order.HistoryOrder, entries)
				}
				if !ok {
					continue
				}
				evKey := transferEndpointKey{accountID: accountID, ticket: order.Ticket, revision: order.Revision}
				result[evKey] = &transferEvidence{
					event: analytics.Event{
						TimeMS:         stamp,
						AccountID:      accountID,
						Ticket:         order.Ticket,
						Revision:       order.Revision,
						Kind:           category,
						Amount:         order.NetProfit.Mul(*source.account.USDScale),
						Classification: key,
						SourceRunID:    order.SourceRunID,
					},
					key:     key,
					ruleset: *source.server.ActiveTimeRulesetID,
				}
			}
		}
	}
	return result, nil
}

func (s *Service) transferEndpoint(ctx context.Context, tx *gorm.DB, id string, ticket int64, revision int64) (*transferEvidence, error) {
	tx = tx.WithContext(ctx)
	var account storage.Account
	if err := tx.First(&account, "id=?", id).Error; err != nil {
		if err == storage.ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	if account.USDScale == nil {
		return nil, nil
	}
	var order storage.HistoryOrder
	found := currentHistory(tx, id).Where("o.ticket=? AND o.revision=?", ticket, revision).Select("o.*").Limit(1).Scan(&order)
	if found.Error != nil {
		return nil, found.Error
	}
	if found.RowsAffected == 0 || order.Command != 6 || order.UnitRevision != account.UnitRevision {
		return nil, nil
	}
	entry, err := readFundEntry(tx, order)
	if err != nil {
		return nil, err
	}
	if entry.NeedsReview || entry.Classification == nil {
		return nil, nil
	}
	c := entry.Classification
	if c.Category != "transfer_in" && c.Category != "transfer_out" {
		return nil, nil
	}
	key := fmt.Sprintf("manual:%d", c.Revision)
	if c.Source == "automatic" {
		key = "automatic:" + c.RuleVersion
	}
	var server storage.Server
	if err := tx.First(&server, "id=?", account.ServerID).Error; err != nil {
		return nil, err
	}
	if server.ActiveTimeRulesetID == nil {
		return nil, nil
	}
	wall, margin := int64(order.EventTimeWall)*1000, int64(14*time.Hour/time.Millisecond)
	entries, _, err := historicalTimeEntries(ctx, tx, server, max(0, wall-margin), wall+margin)
	if err != nil {
		return nil, err
	}
	stamp, ok := historyOrderUTC(order, entries)
	if !ok {
		return nil, nil
	}
	return &transferEvidence{event: analytics.Event{TimeMS: stamp, AccountID: id, Ticket: ticket, Revision: revision, Kind: c.Category,
		Amount: order.NetProfit.Mul(*account.USDScale), Classification: key, SourceRunID: order.SourceRunID}, key: key, ruleset: *server.ActiveTimeRulesetID}, nil
}

func (s *Service) MatchAnalyticsTransfer(ctx context.Context, input TransferInput) (storage.TransferMatch, error) {
	var match storage.TransferMatch
	reason := strings.TrimSpace(input.Reason)
	if !clean(reason, 1, 500) || input.OutAccountID == input.InAccountID || input.OutTicket <= 0 || input.InTicket <= 0 || input.OutRevision <= 0 || input.InRevision <= 0 {
		return match, &InputError{"请选择不同账户的转出与转入流水，并填写核对依据"}
	}
	err := s.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		out, err := s.transferEndpoint(ctx, tx, input.OutAccountID, input.OutTicket, input.OutRevision)
		if err != nil {
			return err
		}
		in, err := s.transferEndpoint(ctx, tx, input.InAccountID, input.InTicket, input.InRevision)
		if err != nil {
			return err
		}
		if out == nil || in == nil {
			return storage.ErrConflict
		}
		if out.event.Kind != "transfer_out" || in.event.Kind != "transfer_in" || out.event.Amount.Sign() >= 0 || in.event.Amount.Sign() <= 0 ||
			!out.event.Amount.Abs().Equal(in.event.Amount) || out.event.TimeMS > in.event.TimeMS {
			return &InputError{"转账方向、美元换算金额或到账顺序不匹配，费用需单独拆清"}
		}
		match = storage.TransferMatch{ID: storage.NewID(), OutAccountID: input.OutAccountID, OutTicket: input.OutTicket, OutRevision: input.OutRevision,
			InAccountID: input.InAccountID, InTicket: input.InTicket, InRevision: input.InRevision, OutClassification: out.key, InClassification: in.key,
			OutRuleset: out.ruleset, InRuleset: in.ruleset, OutMS: out.event.TimeMS, InMS: in.event.TimeMS, AmountUSD: in.event.Amount, Reason: reason, CreatedAtMS: s.Now().UnixMilli()}
		return tx.Create(&match).Error
	})
	return match, err
}
