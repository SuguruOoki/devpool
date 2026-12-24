package daemon

import (
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SuguruOoki/devpool/internal/paths"
	"github.com/SuguruOoki/devpool/internal/pressure"
	"github.com/SuguruOoki/devpool/internal/store"
)

func TestReloadConcurrentReservations(t *testing.T) {
	t.Setenv("DEVPOOL_HOME", t.TempDir())
	d := budgetDaemon()
	d.paths = paths.Resolve()
	if err := d.paths.EnsureAll(); err != nil {
		t.Fatal(err)
	}
	d.logger = log.New(io.Discard, "", 0)
	d.press = pressure.New(PressureConfig(d.cfg.Pressure))
	s, err := store.Open(d.paths.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d.store = s
	d.keepOutput(1, time.Now(), []byte("sample"))
	file := d.paths.ConfigFile()
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("config_version: 1\nbrowser:\n  max_contexts: 1\nlogs:\n  mode: \"off\"\nresources:\n  max_cpus: 3\n  emergency_reserve_gb: 1\n")
	lease, why, _ := d.reserveBrowser()
	if lease == nil {
		t.Fatal(why)
	}
	defer lease()
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				d.configSnapshot()
				d.resources()
				d.machineView()
				if rel, _, _ := d.reserveBrowser(); rel != nil {
					rel()
				}
			}
		}()
	}
	for range 10 {
		if err := d.reload(false); err != nil {
			wg.Wait()
			t.Fatal(err)
		}
	}
	wg.Wait()
	cfg, _ := d.configSnapshot()
	r := d.resources()
	if cfg.Browser.MaxContexts != 2 || !strings.Contains(strings.Join(d.configWarnings(), " "), "再起動") ||
		r.ExternalCPUs != 1 || r.Limits.CPUs != 3 || r.Limits.ReserveMiB != 1024 || d.retained(1, "") != nil {
		t.Fatal("mixed new and old limits, interrupted lease, or stale output", cfg.Browser.MaxContexts, r.Limits, r.ExternalCPUs)
	}
	write("config_version: 234\n")
	if err := d.reload(false); err == nil || d.resources().Limits.CPUs != 3 {
		t.Fatal("unsupported file changed running state")
	}
	lease()
	if d.resources().ExternalCPUs != 0 {
		t.Fatal("reservation leak")
	}
}
