package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

type fakeService struct {
	queries     []svc.Status
	queryErrs   []error
	queryCalls  int
	startCalls  int
	startErr    error
	controlResp svc.Status
	controlErr  error
	stopCalls   int
}

func (f *fakeService) Start(args ...string) error {
	f.startCalls++
	return f.startErr
}

func (f *fakeService) Query() (svc.Status, error) {
	idx := f.queryCalls
	f.queryCalls++
	var err error
	if idx < len(f.queryErrs) {
		err = f.queryErrs[idx]
	}
	if err != nil {
		return svc.Status{}, err
	}
	if idx < len(f.queries) {
		return f.queries[idx], nil
	}
	if len(f.queries) > 0 {
		return f.queries[len(f.queries)-1], nil
	}
	return svc.Status{}, nil
}

func (f *fakeService) Control(c svc.Cmd) (svc.Status, error) {
	if c == svc.Stop {
		f.stopCalls++
	}
	return f.controlResp, f.controlErr
}

func TestToMgrStartType(t *testing.T) {
	cases := []struct {
		in   string
		want uint32
	}{
		{StartTypeAuto, mgr.StartAutomatic},
		{StartTypeManual, mgr.StartManual},
		{StartTypeDisabled, mgr.StartDisabled},
		{"", mgr.StartAutomatic},
		{"unknown", mgr.StartAutomatic},
	}
	for _, tc := range cases {
		if got := toMgrStartType(tc.in); got != tc.want {
			t.Errorf("toMgrStartType(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestGetAbsPath(t *testing.T) {
	abs := `C:\temp\wrapper.toml`
	got, err := getAbsPath(abs, true)
	if err != nil || got != abs {
		t.Fatalf("getAbsPath(abs) = (%q, %v), want (%q, nil)", got, err, abs)
	}

	exeDir, err := getExeDir()
	if err != nil {
		t.Fatal(err)
	}
	gotSvc, err := getAbsPath("wrapper.toml", true)
	if err != nil {
		t.Fatal(err)
	}
	wantSvc := filepath.Join(exeDir, "wrapper.toml")
	if gotSvc != wantSvc {
		t.Errorf("service relative path = %q, want %q", gotSvc, wantSvc)
	}
}

func TestStopServiceStatus(t *testing.T) {
	specificErr := uint32(windows.ERROR_SERVICE_SPECIFIC_ERROR)

	t.Run("control returns stopped but query reports service-specific error", func(t *testing.T) {
		f := &fakeService{
			controlResp: svc.Status{State: svc.Stopped},
			queries: []svc.Status{
				{State: svc.Running},
				{State: svc.Stopped, Win32ExitCode: specificErr, ServiceSpecificExitCode: 1},
			},
		}
		err := stopServiceStatus(f, "TestSvc", time.Second)
		if err == nil || !strings.Contains(err.Error(), "service-specific exit code 1") {
			t.Fatalf("got err=%v, want service-specific exit code 1", err)
		}
		if f.queryCalls != 2 || f.stopCalls != 1 {
			t.Errorf("queryCalls=%d stopCalls=%d, want 2, 1", f.queryCalls, f.stopCalls)
		}
	})

	t.Run("service-specific error with zero code still errors", func(t *testing.T) {
		f := &fakeService{
			queries: []svc.Status{
				{State: svc.Running},
				{State: svc.Stopped, Win32ExitCode: specificErr, ServiceSpecificExitCode: 0},
			},
		}
		err := stopServiceStatus(f, "TestSvc", time.Second)
		if err == nil || !strings.Contains(err.Error(), "service-specific exit code 0") {
			t.Fatalf("got err=%v, want service-specific exit code 0", err)
		}
	})

	t.Run("win32 exit code 5 returns error", func(t *testing.T) {
		f := &fakeService{
			queries: []svc.Status{
				{State: svc.Running},
				{State: svc.Stopped, Win32ExitCode: 5},
			},
		}
		err := stopServiceStatus(f, "TestSvc", time.Second)
		if err == nil || !strings.Contains(err.Error(), "win32 exit code 5") {
			t.Fatalf("got err=%v, want win32 exit code 5", err)
		}
	})

	t.Run("normal stop succeeds", func(t *testing.T) {
		f := &fakeService{
			queries: []svc.Status{
				{State: svc.Running},
				{State: svc.Stopped},
			},
		}
		if err := stopServiceStatus(f, "TestSvc", time.Second); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
	})

	t.Run("already stopped ignores historical exit code and does not resend stop", func(t *testing.T) {
		f := &fakeService{
			queries: []svc.Status{
				{State: svc.Stopped, Win32ExitCode: specificErr, ServiceSpecificExitCode: 9},
			},
		}
		if err := stopServiceStatus(f, "TestSvc", time.Second); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if f.stopCalls != 0 {
			t.Errorf("stopCalls=%d, want 0", f.stopCalls)
		}
	})

	t.Run("stop pending waits without resending stop", func(t *testing.T) {
		f := &fakeService{
			queries: []svc.Status{
				{State: svc.StopPending},
				{State: svc.Stopped},
			},
		}
		if err := stopServiceStatus(f, "TestSvc", time.Second); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if f.stopCalls != 0 {
			t.Errorf("stopCalls=%d, want 0", f.stopCalls)
		}
	})

	t.Run("polls running to stop pending to stopped", func(t *testing.T) {
		f := &fakeService{
			queries: []svc.Status{
				{State: svc.Running},
				{State: svc.StopPending},
				{State: svc.Stopped},
			},
		}
		if err := stopServiceStatus(f, "TestSvc", 2*time.Second); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if f.queryCalls != 3 || f.stopCalls != 1 {
			t.Errorf("queryCalls=%d stopCalls=%d, want 3, 1", f.queryCalls, f.stopCalls)
		}
	})

	t.Run("query error after control returns error", func(t *testing.T) {
		f := &fakeService{
			queries:   []svc.Status{{State: svc.Running}},
			queryErrs: []error{nil, errors.New("boom")},
		}
		err := stopServiceStatus(f, "TestSvc", time.Second)
		if err == nil || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("got err=%v, want boom", err)
		}
	})

	t.Run("control error returns error", func(t *testing.T) {
		f := &fakeService{
			queries:    []svc.Status{{State: svc.Running}},
			controlErr: errors.New("denied"),
		}
		err := stopServiceStatus(f, "TestSvc", time.Second)
		if err == nil || !strings.Contains(err.Error(), "denied") {
			t.Fatalf("got err=%v, want denied", err)
		}
	})

	t.Run("timeout while stop pending", func(t *testing.T) {
		f := &fakeService{
			queries: []svc.Status{
				{State: svc.Running},
				{State: svc.StopPending},
			},
		}
		err := stopServiceStatus(f, "TestSvc", 50*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "timeout") {
			t.Fatalf("got err=%v, want timeout", err)
		}
	})
}

func TestStartServiceStatus(t *testing.T) {
	specificErr := uint32(windows.ERROR_SERVICE_SPECIFIC_ERROR)

	t.Run("reaches running", func(t *testing.T) {
		f := &fakeService{
			queries: []svc.Status{
				{State: svc.StartPending},
				{State: svc.Running},
			},
		}
		if err := startServiceStatus(f, "TestSvc", 2*time.Second); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if f.startCalls != 1 {
			t.Errorf("startCalls=%d, want 1", f.startCalls)
		}
	})

	t.Run("start error does not query", func(t *testing.T) {
		f := &fakeService{
			startErr: errors.New("start failed"),
		}
		err := startServiceStatus(f, "TestSvc", time.Second)
		if err == nil || !strings.Contains(err.Error(), "start failed") {
			t.Fatalf("got err=%v, want start failed", err)
		}
		if f.startCalls != 1 || f.queryCalls != 0 {
			t.Errorf("startCalls=%d queryCalls=%d, want 1, 0", f.startCalls, f.queryCalls)
		}
	})

	t.Run("stops with service-specific exit code during start", func(t *testing.T) {
		f := &fakeService{
			queries: []svc.Status{
				{State: svc.Stopped, Win32ExitCode: specificErr, ServiceSpecificExitCode: 7},
			},
		}
		err := startServiceStatus(f, "TestSvc", time.Second)
		if err == nil || !strings.Contains(err.Error(), "service-specific exit code 7") {
			t.Fatalf("got err=%v, want service-specific exit code 7", err)
		}
		if f.startCalls != 1 {
			t.Errorf("startCalls=%d, want 1", f.startCalls)
		}
	})

	t.Run("stops with win32 exit code during start", func(t *testing.T) {
		f := &fakeService{
			queries: []svc.Status{
				{State: svc.Stopped, Win32ExitCode: 5},
			},
		}
		err := startServiceStatus(f, "TestSvc", time.Second)
		if err == nil || !strings.Contains(err.Error(), "win32 exit code 5") {
			t.Fatalf("got err=%v, want win32 exit code 5", err)
		}
	})

	t.Run("query error during start returns error", func(t *testing.T) {
		f := &fakeService{
			queryErrs: []error{errors.New("query boom")},
		}
		err := startServiceStatus(f, "TestSvc", time.Second)
		if err == nil || !strings.Contains(err.Error(), "query boom") {
			t.Fatalf("got err=%v, want query boom", err)
		}
	})

	t.Run("stops cleanly during start still errors", func(t *testing.T) {
		f := &fakeService{
			queries: []svc.Status{
				{State: svc.Stopped},
			},
		}
		err := startServiceStatus(f, "TestSvc", time.Second)
		if err == nil || !strings.Contains(err.Error(), "stopped during start") {
			t.Fatalf("got err=%v, want stopped during start", err)
		}
	})

	t.Run("timeout waiting for running", func(t *testing.T) {
		f := &fakeService{
			queries: []svc.Status{
				{State: svc.StartPending},
			},
		}
		err := startServiceStatus(f, "TestSvc", 50*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "timeout") {
			t.Fatalf("got err=%v, want timeout", err)
		}
	})
}
