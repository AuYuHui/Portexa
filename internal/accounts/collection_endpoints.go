package accounts

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"strconv"

	"gorm.io/gorm"
	"portexa/internal/storage"
	"portexa/internal/vault"
)

// Only the legacy ordered preferences are limited by migration 020.
const maxLegacyBackups = 2

func backupIDs(account storage.Account) []string {
	ids := []string{}
	// SQLite enforces valid JSON. The credential envelope authenticates the
	// exact stored value, so a changed list cannot grant credential access.
	_ = json.Unmarshal([]byte(account.BackupEndpointIDs), &ids)
	return ids
}

func credentialAAD(account storage.Account) []byte {
	aad := vault.AAD(account.ID, account.ServerID, account.PinnedEndpointID, account.CredentialVersion)
	if account.BackupEndpointIDs != "" && account.BackupEndpointIDs != "[]" {
		aad = append(aad, '\x00')
		aad = append(aad, account.BackupEndpointIDs...)
	}
	return aad
}

func collectionEndpointID(account storage.Account) string {
	if account.LastCollectionEndpointID != "" {
		return account.LastCollectionEndpointID
	}
	return account.PinnedEndpointID
}

func (s *Service) setBackupEndpoints(tx *gorm.DB, account *storage.Account, ids []string) error {
	if len(ids) > maxLegacyBackups {
		return &InputError{"旧版配置最多可指定两个优先备用点"}
	}
	addresses := map[string]bool{}
	for _, id := range append([]string{account.PinnedEndpointID}, ids...) {
		endpoint, err := s.validEndpoint(tx, id, account.ServerID)
		if err != nil {
			return err
		}
		address := endpointAddress(endpoint)
		if addresses[address] {
			return &InputError{"采集点地址不能重复"}
		}
		addresses[address] = true
	}
	encoded, err := json.Marshal(append([]string{}, ids...))
	if err != nil {
		return err
	}
	account.BackupEndpointIDs = string(encoded)
	return nil
}

func endpointAddress(endpoint storage.Endpoint) string {
	ip, err := netip.ParseAddr(endpoint.IPAddress)
	if err == nil {
		return net.JoinHostPort(ip.Unmap().String(), strconv.Itoa(endpoint.Port))
	}
	return net.JoinHostPort(endpoint.IPAddress, strconv.Itoa(endpoint.Port))
}

func (s *Service) collectionEndpoints(tx *gorm.DB, account storage.Account) ([]storage.Endpoint, error) {
	// The legacy primary and backup IDs remain authenticated by the vault.
	// They only influence ordering. Membership follows live server approvals.
	var rows []storage.Endpoint
	if err := tx.Where("server_id = ? AND state = 'reviewed'", account.ServerID).Order("revision").Find(&rows).Error; err != nil {
		return nil, err
	}
	approved := make(map[string]storage.Endpoint, len(rows))
	unavailable := ErrEndpoint
	for _, ep := range rows {
		if !ep.Approved() {
			continue
		}
		if !s.AllowTarget(ep.IPAddress) {
			unavailable = ErrTarget
			continue
		}
		approved[ep.ID] = ep
	}
	if len(approved) == 0 {
		return nil, unavailable
	}
	available := make([]storage.Endpoint, 0, len(approved))
	seen := make(map[string]bool)
	add := func(id string) {
		ep, ok := approved[id]
		if !ok {
			return
		}
		address := endpointAddress(ep)
		if !seen[address] {
			seen[address] = true
			available = append(available, ep)
		}
	}
	add(account.LastCollectionEndpointID)
	add(account.PinnedEndpointID)
	for _, id := range backupIDs(account) {
		add(id)
	}
	for _, ep := range rows {
		add(ep.ID)
	}
	return available, nil
}

// EndpointSlot returns a redacted slot name ("primary", "backup_1", "backup_2", "other")
// for structured logs without exposing endpoint IDs, IP addresses, or ports.
func EndpointSlot(account storage.Account, endpointID string) string {
	if endpointID == "" {
		return "unknown"
	}
	if endpointID == account.PinnedEndpointID {
		return "primary"
	}
	for i, id := range backupIDs(account) {
		if id == endpointID {
			return fmt.Sprintf("backup_%d", i+1)
		}
	}
	return "other"
}

// PrepareCollectionTarget validates the live account configuration and endpoint
// approval on a read-only connection and returns a fresh credential capability
// without mutating database state. Used by hedged and in-memory live requests.
func (s *Service) PrepareCollectionTarget(ctx context.Context, previous storage.Account, endpointID string) (CollectionTarget, error) {
	var target CollectionTarget
	err := s.Store.Read.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current storage.Account
		if err := tx.First(&current, "id = ?", previous.ID).Error; err != nil {
			return err
		}
		if !current.SyncEnabled || current.RemovedAtMS != nil || current.ConfigVersion != previous.ConfigVersion || current.ServerID != previous.ServerID {
			return storage.ErrConflict
		}
		endpoint, err := s.validEndpoint(tx, endpointID, current.ServerID)
		if err != nil {
			return err
		}
		target, err = s.targetConfig(tx, current, endpoint)
		return err
	})
	return target, err
}
