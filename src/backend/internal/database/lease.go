package database

import (
	"errors"
	"time"

	"gorm.io/gorm"
)

// TryAcquireLease attempts to acquire or renew a named cross-process lease in coordination_leases.
// Works uniformly across SQLite3, PostgreSQL, and MySQL.
func (d *Database) TryAcquireLease(leaseKey, holderID string, ttl time.Duration) bool {
	if d == nil || d.GORM == nil || leaseKey == "" || holderID == "" {
		return true
	}
	if ttl < time.Second {
		ttl = 30 * time.Second
	}
	now := time.Now().UTC()
	exp := now.Add(ttl)

	acquired := false
	_ = d.GORM.Transaction(func(tx *gorm.DB) error {
		var row CoordinationLease
		err := tx.Where("lease_key = ?", leaseKey).First(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			createErr := tx.Create(&CoordinationLease{
				LeaseKey:  leaseKey,
				HolderID:  holderID,
				ExpiresAt: exp,
				UpdatedAt: now,
			}).Error
			if createErr == nil {
				acquired = true
			}
			return nil
		}
		if err != nil {
			return err
		}
		res := tx.Model(&CoordinationLease{}).
			Where("lease_key = ? AND (expires_at <= ? OR holder_id = ?)", leaseKey, now, holderID).
			Updates(map[string]any{
				"holder_id":  holderID,
				"expires_at": exp,
				"updated_at": now,
			})
		if res.Error == nil && res.RowsAffected > 0 {
			acquired = true
		}
		return nil
	})
	return acquired
}
