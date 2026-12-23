package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

func waitForFileLines(t *testing.T, path string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			trimmed := strings.TrimSpace(string(data))
			if trimmed != "" && len(strings.Split(trimmed, "\n")) >= want {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d lines in %s (last=%q, err=%v)", want, path, string(data), err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func runExecuteForTest(t *testing.T, prg *program) (bool, uint32, []svc.Status) {
	t.Helper()
	r := make(chan svc.ChangeRequest)
	s := make(chan svc.Status, 32)
	svcSpecific, code := prg.Execute(nil, r, s)
	close(s)
	var statuses []svc.Status
	for st := range s {
		statuses = append(statuses, st)
	}
	return svcSpecific, code, statuses
}

func waitForState(t *testing.T, s <-chan svc.Status, want svc.State, timeout time.Duration) []svc.Status {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var seen []svc.Status
	for {
		select {
		case st := <-s:
			seen = append(seen, st)
			if st.State == want {
				return seen
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for state %v; seen=%v", want, seen)
		}
	}
}

func TestExtractExitCode(t *testing.T) {
	if got := extractExitCode(nil); got != 0 {
		t.Errorf("extractExitCode(nil) = %d, want 0", got)
	}
	if got := extractExitCode(errors.New("generic")); got != 1 {
		t.Errorf("extractExitCode(generic) = %d, want 1", got)
	}
	err := exec.Command("cmd.exe", "/d", "/c", "exit 7").Run()
	if got := extractExitCode(err); got != 7 {
		t.Errorf("extractExitCode(exit 7) = %d, want 7", got)
	}
}

func TestExecuteNormalExit(t *testing.T) {
	dir := t.TempDir()
	prg := &program{
		configPath: filepath.Join(dir, "wrapper.toml"),
		exeDir:     dir,
		config: &Config{
			Service: ServiceInfo{Name: "TestSvc", ExecRetry: false},
			Exec:    ExecInfo{Command: "cmd.exe", Args: []string{"/d", "/c", "echo ok"}},
		},
	}

	svcSpecific, code, statuses := runExecuteForTest(t, prg)
	if svcSpecific || code != 0 {
		t.Fatalf("Execute() = (%v, %d), want (false, 0)", svcSpecific, code)
	}
	if len(statuses) < 2 || statuses[0].State != svc.StartPending || statuses[1].State != svc.Running {
		t.Fatalf("unexpected statuses: %+v", statuses)
	}
	wantAccepts := svc.AcceptStop | svc.AcceptShutdown
	if statuses[1].Accepts != wantAccepts {
		t.Errorf("Running Accepts = %v, want %v", statuses[1].Accepts, wantAccepts)
	}
}

func TestExecuteNonZeroExitNoRetry(t *testing.T) {
	dir := t.TempDir()
	prg := &program{
		configPath: filepath.Join(dir, "wrapper.toml"),
		exeDir:     dir,
		config: &Config{
			Service: ServiceInfo{Name: "TestSvc", ExecRetry: false},
			Exec:    ExecInfo{Command: "cmd.exe", Args: []string{"/d", "/c", "exit 7"}},
		},
	}

	svcSpecific, code, statuses := runExecuteForTest(t, prg)
	if !svcSpecific || code != 7 {
		t.Fatalf("Execute() = (%v, %d), want (true, 7)", svcSpecific, code)
	}
	if len(statuses) < 2 || statuses[0].State != svc.StartPending || statuses[1].State != svc.Running {
		t.Fatalf("unexpected statuses: %+v", statuses)
	}
}

func TestExecuteMissingExecutable(t *testing.T) {
	dir := t.TempDir()
	prg := &program{
		configPath: filepath.Join(dir, "wrapper.toml"),
		exeDir:     dir,
		config: &Config{
			Service: ServiceInfo{Name: "TestSvc", ExecRetry: true, ExecMaxRetry: 3},
			Exec:    ExecInfo{Command: filepath.Join(dir, "absent.exe")},
		},
	}

	svcSpecific, code, statuses := runExecuteForTest(t, prg)
	if !svcSpecific || code != 1 {
		t.Fatalf("Execute() = (%v, %d), want (true, 1)", svcSpecific, code)
	}
	if len(statuses) != 1 || statuses[0].State != svc.StartPending {
		t.Fatalf("expected only StartPending on start failure, got: %+v", statuses)
	}
}

func TestExecuteRetryMaxCount(t *testing.T) {
	dir := t.TempDir()
	counterFile := filepath.Join(dir, "runs.txt")
	cfgPath := filepath.Join(dir, "wrapper.toml")
	cfgContent := `[service]
name = "TestSvc"
exec_retry = true
exec_max_retry = 1

[exec]
command = "cmd.exe"
args = ["/d", "/c", "echo run>>runs.txt & exit 7"]
`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	prg := &program{
		configPath: cfgPath,
		exeDir:     dir,
		config:     cfg,
	}

	svcSpecific, code, _ := runExecuteForTest(t, prg)
	if !svcSpecific || code != 7 {
		t.Fatalf("Execute() = (%v, %d), want (true, 7)", svcSpecific, code)
	}

	data, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Errorf("expected 2 runs (initial + 1 retry), got %d: %q", len(lines), string(data))
	}
}

func TestHelperChildProcess(t *testing.T) {
	if os.Getenv("SABISU_TEST_HELPER_CHILD") != "1" {
		return
	}
	f, err := os.OpenFile("runs.txt", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		os.Exit(2)
	}
	if _, err := fmt.Fprintf(f, "%d\n", os.Getpid()); err != nil {
		_ = f.Close()
		os.Exit(2)
	}
	if err := f.Close(); err != nil {
		os.Exit(2)
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func TestExecuteStopAndShutdown(t *testing.T) {
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	for _, cmd := range []struct {
		name      string
		req       svc.Cmd
		forceKill bool
	}{
		{"Stop", svc.Stop, false},
		{"Shutdown", svc.Shutdown, false},
		{"Stop_CtrlBreakFails_FallsBackToKill", svc.Stop, true},
		{"Shutdown_CtrlBreakFails_FallsBackToKill", svc.Shutdown, true},
	} {
		t.Run(cmd.name, func(t *testing.T) {
			if cmd.forceKill {
				orig := sendCtrlBreak
				sendCtrlBreak = func(pid uint32) error {
					return windows.ERROR_INVALID_HANDLE
				}
				t.Cleanup(func() { sendCtrlBreak = orig })
			}

			dir := t.TempDir()
			readyFile := filepath.Join(dir, "runs.txt")
			prg := &program{
				configPath: filepath.Join(dir, "wrapper.toml"),
				exeDir:     dir,
				config: &Config{
					Service: ServiceInfo{Name: "TestSvc", ExecRetry: true, ExecMaxRetry: 5},
					Exec: ExecInfo{
						Command: testExe,
						Args:    []string{"-test.run=^TestHelperChildProcess$"},
						Envs:    []string{"SABISU_TEST_HELPER_CHILD=1"},
					},
				},
			}

			r := make(chan svc.ChangeRequest, 2)
			s := make(chan svc.Status, 32)
			type result struct {
				svcSpecific bool
				code        uint32
			}
			done := make(chan result, 1)
			go func() {
				sp, code := prg.Execute(nil, r, s)
				done <- result{svcSpecific: sp, code: code}
			}()

			waitForState(t, s, svc.Running, 5*time.Second)
			waitForFileLines(t, readyFile, 1, 5*time.Second)

			// Verify Interrogate echoes the complete CurrentStatus (including Accepts).
			cur := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown, CheckPoint: 7, WaitHint: 1234}
			r <- svc.ChangeRequest{Cmd: svc.Interrogate, CurrentStatus: cur}
			gotStatuses := waitForState(t, s, svc.Running, 2*time.Second)
			if got := gotStatuses[len(gotStatuses)-1]; got != cur {
				t.Fatalf("Interrogate returned %+v, want %+v", got, cur)
			}

			r <- svc.ChangeRequest{Cmd: cmd.req}
			waitForState(t, s, svc.StopPending, 5*time.Second)

			select {
			case res := <-done:
				if res.svcSpecific || res.code != 0 {
					t.Fatalf("Execute() = (%v, %d), want (false, 0)", res.svcSpecific, res.code)
				}
			case <-time.After(15 * time.Second):
				t.Fatalf("timed out waiting for Execute to exit after %s", cmd.name)
			}

			data, err := os.ReadFile(readyFile)
			if err != nil {
				t.Fatal(err)
			}
			if lines := strings.Split(strings.TrimSpace(string(data)), "\n"); len(lines) != 1 {
				t.Errorf("expected 1 run (no retry after %s), got %d", cmd.name, len(lines))
			}
		})
	}
}

func TestExecuteStopDuringRetryWait(t *testing.T) {
	dir := t.TempDir()
	counterFile := filepath.Join(dir, "runs.txt")
	prg := &program{
		configPath: filepath.Join(dir, "wrapper.toml"),
		exeDir:     dir,
		config: &Config{
			Service: ServiceInfo{Name: "TestSvc", ExecRetry: true, ExecMaxRetry: 5},
			Exec:    ExecInfo{Command: "cmd.exe", Args: []string{"/d", "/c", "echo run>>runs.txt & exit 7"}},
		},
	}

	r := make(chan svc.ChangeRequest, 1)
	s := make(chan svc.Status, 32)
	done := make(chan struct {
		svcSpecific bool
		code        uint32
	}, 1)
	go func() {
		sp, code := prg.Execute(nil, r, s)
		done <- struct {
			svcSpecific bool
			code        uint32
		}{sp, code}
	}()

	waitForState(t, s, svc.Running, 5*time.Second)
	waitForFileLines(t, counterFile, 1, 5*time.Second)
	// Allow the child to exit so Execute enters retryDelay.
	time.Sleep(150 * time.Millisecond)

	start := time.Now()
	r <- svc.ChangeRequest{Cmd: svc.Stop}

	select {
	case res := <-done:
		if res.svcSpecific || res.code != 0 {
			t.Fatalf("Execute() = (%v, %d), want (false, 0)", res.svcSpecific, res.code)
		}
		if elapsed := time.Since(start); elapsed > 700*time.Millisecond {
			t.Errorf("Stop during retry wait took %v, expected immediate return", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Execute to stop during retry wait")
	}

	data, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 {
		t.Errorf("expected exactly 1 run before Stop, got %d: %q", len(lines), string(data))
	}
}

func TestExecuteReloadDisablesRetryAndLowersMaxRetry(t *testing.T) {
	t.Run("disable retry preserves last exit code", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "wrapper.toml")
		initial := `[service]
name = "TestSvc"
exec_retry = true
exec_max_retry = 5

[exec]
command = "cmd.exe"
args = ["/d", "/c", "echo run>>runs.txt & exit 7"]
`
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(cfgPath)
		if err != nil {
			t.Fatal(err)
		}

		prg := &program{configPath: cfgPath, exeDir: dir, config: cfg}
		r := make(chan svc.ChangeRequest)
		s := make(chan svc.Status, 32)
		done := make(chan struct {
			sp   bool
			code uint32
		}, 1)
		go func() {
			sp, code := prg.Execute(nil, r, s)
			done <- struct {
				sp   bool
				code uint32
			}{sp, code}
		}()

		waitForState(t, s, svc.Running, 5*time.Second)
		updated := strings.Replace(initial, "exec_retry = true", "exec_retry = false", 1)
		if err := os.WriteFile(cfgPath, []byte(updated), 0o600); err != nil {
			t.Fatal(err)
		}

		select {
		case res := <-done:
			if !res.sp || res.code != 7 {
				t.Fatalf("Execute() = (%v, %d), want (true, 7)", res.sp, res.code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Execute to stop after disabling retry")
		}

		data, err := os.ReadFile(filepath.Join(dir, "runs.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if lines := strings.Split(strings.TrimSpace(string(data)), "\n"); len(lines) != 1 {
			t.Errorf("expected 1 run, got %d", len(lines))
		}
	})

	t.Run("lowering max retry prevents extra retry", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "wrapper.toml")
		initial := `[service]
name = "TestSvc"
exec_retry = true
exec_max_retry = 5

[exec]
command = "cmd.exe"
args = ["/d", "/c", "echo run>>runs.txt & exit 7"]
`
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(cfgPath)
		if err != nil {
			t.Fatal(err)
		}

		prg := &program{configPath: cfgPath, exeDir: dir, config: cfg}
		r := make(chan svc.ChangeRequest)
		s := make(chan svc.Status, 32)
		done := make(chan struct {
			sp   bool
			code uint32
		}, 1)
		go func() {
			sp, code := prg.Execute(nil, r, s)
			done <- struct {
				sp   bool
				code uint32
			}{sp, code}
		}()

		waitForState(t, s, svc.Running, 5*time.Second)
		// Synchronize on the second run (retry 1) before lowering exec_max_retry to 1.
		waitForFileLines(t, filepath.Join(dir, "runs.txt"), 2, 5*time.Second)
		updated := strings.Replace(initial, "exec_max_retry = 5", "exec_max_retry = 1", 1)
		if err := os.WriteFile(cfgPath, []byte(updated), 0o600); err != nil {
			t.Fatal(err)
		}

		select {
		case res := <-done:
			if !res.sp || res.code != 7 {
				t.Fatalf("Execute() = (%v, %d), want (true, 7)", res.sp, res.code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Execute to stop after lowering max retry")
		}

		data, err := os.ReadFile(filepath.Join(dir, "runs.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if lines := strings.Split(strings.TrimSpace(string(data)), "\n"); len(lines) != 2 {
			t.Errorf("expected 2 runs (initial + 1 retry), got %d", len(lines))
		}
	})
}

func TestInitLoggerValidation(t *testing.T) {
	dir := t.TempDir()

	t.Run("rejects existing directory", func(t *testing.T) {
		prg := &program{
			isService: true,
			config:    &Config{Log: LogInfo{Path: dir}},
		}
		err := prg.initLogger()
		if err == nil || !strings.Contains(err.Error(), "is a directory") {
			t.Fatalf("got err=%v, want directory error", err)
		}
	})

	t.Run("fails when parent path is a regular file", func(t *testing.T) {
		parentFile := filepath.Join(dir, "not-a-dir")
		if err := os.WriteFile(parentFile, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		prg := &program{
			isService: true,
			config:    &Config{Log: LogInfo{Path: filepath.Join(parentFile, "wrapper.log")}},
		}
		err := prg.initLogger()
		if err == nil || !strings.Contains(err.Error(), "write log file") {
			t.Fatalf("got err=%v, want write log file error", err)
		}
	})
}
