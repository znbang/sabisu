package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/znbang/logtate"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/debug"
)

const (
	gracefulStopTimeout = 10 * time.Second
	forceStopTimeout    = 5 * time.Second
	cmdWaitDelay        = 3 * time.Second
	retryDelay          = time.Second
	stopPollInterval    = 2 * time.Second
)

var _ svc.Handler = (*program)(nil)

var sendCtrlBreak = func(pid uint32) error {
	return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, pid)
}

type program struct {
	configPath string
	config     *Config
	exeDir     string
	isService  bool
	logWriter  io.Writer
	elog       debug.Log
}

type childExit struct {
	err      error
	exitCode uint32
}

type childProc struct {
	cmd  *exec.Cmd
	done <-chan childExit
}

func (p *program) logEventError(err error) {
	if p.elog != nil {
		_ = p.elog.Error(1, err.Error())
	}
	log.Println(err)
}

func (p *program) initLogger() error {
	p.logWriter = log.Writer()

	// log to file when running as service
	if p.isService {
		logPath := p.config.Log.Path
		if logPath == "" {
			logPath = "wrapper.log"
		}

		logAbsPath, err := getAbsPath(logPath, p.isService)
		if err != nil {
			return err
		}

		if info, statErr := os.Stat(logAbsPath); statErr == nil && info.IsDir() {
			return fmt.Errorf("log path is a directory: %s", logAbsPath)
		}

		p.logWriter = logtate.New(logtate.Option{
			Path:      logAbsPath,
			MaxBackup: p.config.Log.MaxBackup,
			MaxSize:   p.config.Log.MaxSize,
		})
		if _, err := fmt.Fprintf(p.logWriter, "%s starting service\n", time.Now().Format("2006/01/02 15:04:05")); err != nil {
			return fmt.Errorf("write log file %s failed: %w", logAbsPath, err)
		}
		log.SetOutput(p.logWriter)
	} else {
		log.Println("starting service")
	}

	return nil
}

func isJavaExecutable(cmd string) bool {
	return cmd == "java" || cmd == "java.exe" || cmd == "javaw" || cmd == "javaw.exe"
}

func getJavaPath(cmd string) (string, error) {
	// get current version
	regPath := "SOFTWARE\\JavaSoft\\JDK"

	k, err := registry.OpenKey(registry.LOCAL_MACHINE, regPath, registry.READ)
	if err != nil {
		return "", err
	}
	defer k.Close()

	currentVersion, _, err := k.GetStringValue("CurrentVersion")
	if err != nil {
		return "", err
	}

	// get java home
	jdkPath := regPath + "\\" + currentVersion

	jdkKey, err := registry.OpenKey(registry.LOCAL_MACHINE, jdkPath, registry.READ)
	if err != nil {
		return "", err
	}
	defer jdkKey.Close()

	javaHome, _, err := jdkKey.GetStringValue("JavaHome")
	if err != nil {
		return "", err
	}

	return filepath.Join(javaHome, "bin", cmd), nil
}

func getCmdPath(cmd string) string {
	if filepath.IsAbs(cmd) {
		return cmd
	}

	if isJavaExecutable(cmd) {
		if javaPath, err := getJavaPath(cmd); err == nil {
			return javaPath
		}
	}

	return cmd
}

func extractExitCode(err error) uint32 {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() != 0 {
		return uint32(exitErr.ExitCode())
	}
	return 1
}

func (p *program) startChild() (*childProc, error) {
	cmd := exec.Command(getCmdPath(p.config.Exec.Command), p.config.Exec.Args...)
	cmd.Env = append(os.Environ(), p.config.Exec.Envs...)
	cmd.Dir = p.exeDir
	cmd.Stdout = p.logWriter
	cmd.Stderr = p.logWriter
	cmd.WaitDelay = cmdWaitDelay
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("exec failed: %w", err)
	}

	log.Println("exec:", cmd.Path)

	done := make(chan childExit, 1)
	go func() {
		err := cmd.Wait()
		if errors.Is(err, exec.ErrWaitDelay) {
			log.Printf("process wait delay exceeded (%v); output pipes were closed\n", cmdWaitDelay)
			if cmd.ProcessState != nil {
				code := cmd.ProcessState.ExitCode()
				if code == 0 {
					done <- childExit{err: nil, exitCode: 0}
					return
				}
				done <- childExit{err: err, exitCode: uint32(code)}
				return
			}
		}
		done <- childExit{
			err:      err,
			exitCode: extractExitCode(err),
		}
	}()

	return &childProc{
		cmd:  cmd,
		done: done,
	}, nil
}

func waitForExit(done <-chan childExit, timeout time.Duration, s chan<- svc.Status, checkPoint *uint32, waitHint time.Duration) bool {
	if done == nil {
		return true
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	ticker := time.NewTicker(stopPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			return true
		case <-ticker.C:
			*checkPoint++
			s <- svc.Status{
				State:      svc.StopPending,
				CheckPoint: *checkPoint,
				WaitHint:   uint32(waitHint / time.Millisecond),
			}
		case <-timer.C:
			return false
		}
	}
}

func (p *program) stopChild(child *childProc, s chan<- svc.Status) error {
	if child == nil || child.cmd == nil || child.cmd.Process == nil || child.done == nil {
		return nil
	}

	checkPoint := uint32(1)
	totalHint := gracefulStopTimeout + forceStopTimeout
	s <- svc.Status{
		State:      svc.StopPending,
		CheckPoint: checkPoint,
		WaitHint:   uint32(totalHint / time.Millisecond),
	}

	// Attempt graceful console Ctrl+Break first.
	gracefulErr := sendCtrlBreak(uint32(child.cmd.Process.Pid))
	if gracefulErr == nil {
		if waitForExit(child.done, gracefulStopTimeout, s, &checkPoint, totalHint) {
			return nil
		}
		log.Printf("graceful stop timed out after %v, killing process\n", gracefulStopTimeout)
	} else {
		log.Printf("graceful Ctrl+Break signal failed: %v, killing process\n", gracefulErr)
	}

	if err := child.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		log.Println("kill process failed:", err)
	}

	if !waitForExit(child.done, forceStopTimeout, s, &checkPoint, forceStopTimeout) {
		return fmt.Errorf("timed out waiting for process %d to exit after %v", child.cmd.Process.Pid, forceStopTimeout)
	}

	return nil
}

func (p *program) Execute(args []string, r <-chan svc.ChangeRequest, s chan<- svc.Status) (bool, uint32) {
	const cmdsAccepted = svc.AcceptStop | svc.AcceptShutdown

	s <- svc.Status{State: svc.StartPending, CheckPoint: 1, WaitHint: 5000}

	if err := p.initLogger(); err != nil {
		p.logEventError(fmt.Errorf("init logger failed: %w", err))
		return true, 1
	}

	child, err := p.startChild()
	if err != nil {
		p.logEventError(err)
		return true, 1
	}

	s <- svc.Status{State: svc.Running, Accepts: cmdsAccepted}

	retryCount := 0
	var lastExit childExit
	var retryTimer *time.Timer
	var retryCh <-chan time.Time

	stopRetryTimer := func() {
		if retryTimer != nil {
			if !retryTimer.Stop() {
				select {
				case <-retryTimer.C:
				default:
				}
			}
			retryTimer = nil
			retryCh = nil
		}
	}
	defer stopRetryTimer()

	exitResult := func(exit childExit) (svcSpecific bool, exitCode uint32) {
		if exit.err != nil {
			return true, exit.exitCode
		}
		return false, 0
	}

	scheduleRetry := func(exit childExit) (shouldExit bool, svcSpecific bool, exitCode uint32) {
		lastExit = exit
		if !p.config.Service.ExecRetry {
			svcSpecific, exitCode = exitResult(exit)
			return true, svcSpecific, exitCode
		}
		if p.config.Service.ExecMaxRetry != 0 && retryCount >= p.config.Service.ExecMaxRetry {
			svcSpecific, exitCode = exitResult(exit)
			return true, svcSpecific, exitCode
		}
		stopRetryTimer()
		retryTimer = time.NewTimer(retryDelay)
		retryCh = retryTimer.C
		return false, false, 0
	}

	var doneCh <-chan childExit = child.done

	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				s <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				stopRetryTimer()
				if c.Cmd == svc.Shutdown {
					log.Println("shutdown machine")
				}
				log.Println("stopping service")
				if err := p.stopChild(child, s); err != nil {
					p.logEventError(err)
					return true, 1
				}
				return false, 0
			default:
			}

		case exit := <-doneCh:
			if exit.err != nil {
				log.Println(exit.err)
			}
			child = nil
			doneCh = nil

			if shouldExit, svcSpecific, code := scheduleRetry(exit); shouldExit {
				return svcSpecific, code
			}

		case <-retryCh:
			retryTimer = nil
			retryCh = nil

			// Reload config
			if newConfig, err := loadConfig(p.configPath); err != nil {
				log.Printf("failed to reload config: %v, using existing config\n", err)
			} else {
				p.config = newConfig
				if !p.config.Service.ExecRetry {
					log.Println("retry disabled in new config, stopping")
					return exitResult(lastExit)
				}
				if p.config.Service.ExecMaxRetry != 0 && retryCount >= p.config.Service.ExecMaxRetry {
					log.Printf("retry limit (%d) reached in new config, stopping\n", p.config.Service.ExecMaxRetry)
					return exitResult(lastExit)
				}
			}

			retryCount++
			log.Printf("retry %d...\n", retryCount)

			newChild, err := p.startChild()
			if err != nil {
				log.Println(err)
				if shouldExit, svcSpecific, code := scheduleRetry(childExit{err: err, exitCode: 1}); shouldExit {
					return svcSpecific, code
				}
				continue
			}
			child = newChild
			doneCh = child.done
		}
	}
}
