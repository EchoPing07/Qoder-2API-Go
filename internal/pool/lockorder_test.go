package pool

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"qoder2api/internal/config"
	"qoder2api/internal/upstream"
)

// TestLockOrderStress verifies the §6.4 unidirectional lock ordering invariant:
// cfg.Get() -> Manager.mu -> Router.mu, with zero deadlocks under concurrent
// ListAccounts, PoolStats, Resolve, NoteSuccess, NoteError, SetManualDisabled,
// cfg.Update, and ProbeAccount calls.
func TestLockOrderStress(t *testing.T) {
	m, _, cfg := newTestPool(t,
		accountSeed{PAT: "pat-1", Note: "n1", Region: upstream.RegionCN},
		accountSeed{PAT: "pat-2", Note: "n2", Region: upstream.RegionCN},
		accountSeed{PAT: "pat-3", Note: "n3", Region: upstream.RegionCN},
		accountSeed{PAT: "pat-4", Note: "n4", Region: upstream.RegionGlobal},
	)
	m.probeFn = func(_ context.Context, _ *upstream.Client) (*upstream.AccountStatus, error) {
		return &upstream.AccountStatus{
			Plan:      "pro",
			UserQuota: &upstream.Quota{Total: 1000, Remaining: 500},
		}, nil
	}
	ids := m.Members()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	done := make(chan struct{})

	wg.Add(6)
	// 1. Snapshot readers (ListAccounts + PoolStats)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = m.ListAccounts()
			_ = m.PoolStats()
		}
	}()
	// 2. Router slow-path writers via Resolve
	go func() {
		defer wg.Done()
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			i++
			_, _ = m.Resolve(upstream.RegionCN, fmt.Sprintf("sess-%d", i), "qwen4-max", nil)
		}
	}()
	// 3. NoteError + NoteSuccess writers
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			m.NoteError(ids[0], "sess-x", "qwen4-max", upstream.ClassifiedError{
				Kind:    upstream.ErrKindServer,
				Message: "500",
			})
			m.NoteSuccess(ids[1], "sess-y", "qwen4-max", false, 1.5, true)
		}
	}()
	// 4. Config updater (exercises cfg.Update lock while pool reads cfg.Get())
	go func() {
		defer wg.Done()
		strats := []string{config.PoolStrategyResetFirst, config.PoolStrategyBalanced, config.PoolStrategyCreditsFirst}
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			i++
			_ = cfg.Update(func(c *config.Config) error {
				c.PoolStrategy = strats[i%len(strats)]
				return nil
			})
		}
	}()
	// 5. Manual toggle writer
	go func() {
		defer wg.Done()
		toggle := false
		for {
			select {
			case <-stop:
				return
			default:
			}
			toggle = !toggle
			_ = m.SetManualDisabled(ids[2], toggle)
		}
	}()
	// 6. Probe runner (network hook outside Manager.mu)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
			_, _ = m.ProbeAccount(context.Background(), ids[0], false)
		}
	}()

	go func() {
		wg.Wait()
		close(done)
	}()

	time.Sleep(1500 * time.Millisecond)
	close(stop)

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock detected: goroutines did not exit cleanly after stop")
	}
}
