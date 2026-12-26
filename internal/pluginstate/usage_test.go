package pluginstate

import (
	"path/filepath"
	"testing"
)

func TestUsageTracksCommittedQuotas(t *testing.T) {
	for _, backend := range []string{"memory", "durable"} {
		t.Run(backend, func(t *testing.T) {
			opts := Options{MaxTotalBytes: 16, MaxValueBytes: 5, MaxKeysPerPlugin: 2}
			if backend == "durable" {
				opts.Path = filepath.Join(t.TempDir(), "state.db")
			}
			s := newStore(t, opts)
			check := func(total int, name string, keys int) {
				t.Helper()
				want := Usage{TotalBytes: total, MaxTotalBytes: 16, MaxValueBytes: 5, MaxKeysPerPlugin: 2, HighestKeyCount: keys, PluginWithMostKeys: name}
				if got := s.Usage(); got == nil || *got != want {
					t.Fatalf("usage = %+v, want %+v", got, want)
				}
			}
			set := func(plugin, key, value string) {
				t.Helper()
				if err := s.Set(plugin, key, value); err != nil {
					t.Fatal(err)
				}
			}
			check(0, "", 0)
			set("@torana/suggestions", "p", "a")
			set("@torana/suggestions", "q", "b")
			check(4, "", 0)
			set("warmer", "z", "a")
			set("guard", "x", "b")
			check(8, "guard", 1) // ties resolve by name
			set("guard", "y", "c")
			set("guard", "y", "abcd")
			if s.Set("guard", "q", "d") == nil || s.Set("warmer", "xx", "ab") == nil {
				t.Fatal("expected rejected key and byte overflows")
			}
			check(13, "guard", 2)
			set("warmer", "b", "cd")
			check(16, "guard", 2)
			if opts.Path != "" {
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				if s.Usage() != nil {
					t.Fatal("closed store reported usage")
				}
				s = newStore(t, opts)
				check(16, "guard", 2)
			}
			if err := s.Delete("guard", "y"); err != nil {
				t.Fatal(err)
			}
			check(11, "warmer", 2)
		})
	}
}
