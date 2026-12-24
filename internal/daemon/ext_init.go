package daemon

import "fmt"

// initExtensions は拡張機能を初期化する。失敗した機能は理由を記録して無効にする（daemon は動き続ける）。
func (d *Daemon) initExtensions() error {
	var errs []error
	if !d.cfg.Sandbox.Enabled {
		d.ext.disabled("sandbox", fmt.Errorf("設定 sandbox.enabled=false"))
	} else if sm, err := newSandboxManager(d); err != nil {
		d.ext.disabled("sandbox", err)
		errs = append(errs, fmt.Errorf("sandbox: %w", err))
	} else {
		d.ext.sandbox = sm
	}
	d.ext.preview = newPreviewManager()
	if err := d.initBrowser(); err != nil {
		d.ext.disabled("browser", err)
		errs = append(errs, fmt.Errorf("browser: %w", err))
	}
	if len(errs) > 0 {
		return fmt.Errorf("%v", errs)
	}
	return nil
}
