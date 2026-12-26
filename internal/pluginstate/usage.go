package pluginstate

import (
	"errors"
	"strings"

	bolt "go.etcd.io/bbolt"
)

// Usage is a bounded snapshot of the quotas enforced by Store. TotalBytes is
// the shared key and value budget in use, including reserved host namespaces.
type Usage struct {
	TotalBytes         int    `json:"total_bytes"`
	MaxTotalBytes      int    `json:"max_total_bytes"`
	MaxValueBytes      int    `json:"max_value_bytes"`
	MaxKeysPerPlugin   int    `json:"max_keys_per_plugin"`
	HighestKeyCount    int    `json:"highest_key_count"`
	PluginWithMostKeys string `json:"plugin_with_most_keys,omitempty"`
}

func (u *Usage) observe(name string, count int) {
	// Host records compete for bytes but are not plugins. Resolve ties
	// deterministically even when iterating the in-memory map.
	if strings.HasPrefix(name, "@torana/") || count < u.HighestKeyCount {
		return
	}
	if count > u.HighestKeyCount || name < u.PluginWithMostKeys {
		u.PluginWithMostKeys, u.HighestKeyCount = name, count
	}
}

// Usage reads only accounting metadata, never individual entries. A nil
// result means usage is unavailable, not that the store is empty.
func (s *Store) Usage() *Usage {
	if s == nil || s.readOnly.Load() || (s.db == nil && s.path != "") {
		return nil
	}
	u := &Usage{MaxTotalBytes: s.maxTotalBytes, MaxValueBytes: s.maxValueBytes, MaxKeysPerPlugin: s.maxKeysPerPlugin}
	if s.db == nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		u.TotalBytes = s.total
		for plugin, entries := range s.data {
			u.observe(plugin, len(entries))
		}
		return u
	}
	err := s.db.View(func(tx *bolt.Tx) error {
		meta, counts := tx.Bucket(bucketMetadata), tx.Bucket(bucketPluginCounts)
		if meta == nil || counts == nil || len(meta.Get(keyTotalBytes)) != 8 {
			return errors.New("invalid state usage metadata")
		}
		u.TotalBytes = int(readUint64(meta.Get(keyTotalBytes)))
		return counts.ForEach(func(name, count []byte) error {
			if len(count) != 8 {
				return errors.New("invalid plugin key-count metadata")
			}
			u.observe(string(name), int(readUint64(count)))
			return nil
		})
	})
	if err != nil {
		return nil
	}
	return u
}
