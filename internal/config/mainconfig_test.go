package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadMainConfig(t *testing.T) {
	cfg, err := ReadMainConfig(testConfigPath("nagios.cfg"))
	if err != nil {
		t.Fatalf("ReadMainConfig failed: %v", err)
	}

	if cfg.LogRotationMethod != 'd' {
		t.Errorf("expected log_rotation_method='d', got '%c'", cfg.LogRotationMethod)
	}
	if cfg.IntervalLength != 60 {
		t.Errorf("expected interval_length=60, got %d", cfg.IntervalLength)
	}
	if cfg.EnableFlapDetection != true {
		t.Errorf("expected enable_flap_detection=true")
	}
	if cfg.LowServiceFlapThreshold != 5.0 {
		t.Errorf("expected low_service_flap_threshold=5.0, got %f", cfg.LowServiceFlapThreshold)
	}
	if cfg.AdminEmail != "admin@example.com" {
		t.Errorf("expected admin_email='admin@example.com', got '%s'", cfg.AdminEmail)
	}
	if cfg.DateFormat != "iso8601" {
		t.Errorf("expected date_format='iso8601', got '%s'", cfg.DateFormat)
	}
	if len(cfg.CfgFiles) != 10 {
		t.Errorf("expected 10 cfg_files, got %d", len(cfg.CfgFiles))
	}
	if len(cfg.CfgDirs) != 1 {
		t.Errorf("expected 1 cfg_dir, got %d", len(cfg.CfgDirs))
	}
	if cfg.ServiceCheckTimeoutState != 'c' {
		t.Errorf("expected service_check_timeout_state='c', got '%c'", cfg.ServiceCheckTimeoutState)
	}
	if !cfg.ProcessPerformanceData {
		t.Error("expected process_performance_data=true")
	}
	if cfg.GlobalHostEventHandler != "global-host-event-handler" {
		t.Errorf("expected global_host_event_handler='global-host-event-handler', got '%s'", cfg.GlobalHostEventHandler)
	}
}

func TestReadMainConfigRelativePaths(t *testing.T) {
	// Create a temp config with relative paths
	dir := t.TempDir()
	content := "log_file=var/nagios.log\ncfg_file=objects/hosts.cfg\nnotification_startup_grace_period=900\n"
	cfgPath := filepath.Join(dir, "nagios.cfg")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadMainConfig(cfgPath)
	if err != nil {
		t.Fatalf("ReadMainConfig failed: %v", err)
	}
	expected := filepath.Join(dir, "var/nagios.log")
	if cfg.LogFile != expected {
		t.Errorf("expected log_file=%q, got %q", expected, cfg.LogFile)
	}
	if cfg.NotificationStartupGracePeriod != 900 {
		t.Errorf("expected notification_startup_grace_period=900, got %d", cfg.NotificationStartupGracePeriod)
	}
}

func TestReadMainConfigStartupGraceEnvironmentOverride(t *testing.T) {
	t.Setenv("GOGIOS_NOTIFICATION_STARTUP_GRACE_PERIOD_SECONDS", "1200")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "nagios.cfg")
	if err := os.WriteFile(cfgPath, []byte("notification_startup_grace_period=900\n"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := ReadMainConfig(cfgPath)
	if err != nil {
		t.Fatalf("ReadMainConfig failed: %v", err)
	}
	if cfg.NotificationStartupGracePeriod != 1200 {
		t.Fatalf("startup grace = %d, want environment override 1200", cfg.NotificationStartupGracePeriod)
	}
}

func TestReadMainConfigRejectsNegativeStartupGraceEnvironmentOverride(t *testing.T) {
	t.Setenv("GOGIOS_NOTIFICATION_STARTUP_GRACE_PERIOD_SECONDS", "-1")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "nagios.cfg")
	if err := os.WriteFile(cfgPath, nil, 0644); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadMainConfig(cfgPath); err == nil {
		t.Fatal("expected negative startup grace override to fail")
	}
}

func TestReadMainConfigRejectsNegativeStartupGraceDirective(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "nagios.cfg")
	if err := os.WriteFile(cfgPath, []byte("notification_startup_grace_period=-1\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadMainConfig(cfgPath); err == nil {
		t.Fatal("expected negative startup grace directive to fail")
	}
}

func testConfigPath(name string) string {
	return filepath.Join(testConfigDir(), name)
}

func testConfigDir() string {
	return filepath.Join(projectRoot(), "test-configs")
}

func projectRoot() string {
	// Walk up from the test file location to find go.mod
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return dir
		}
		dir = parent
	}
}
