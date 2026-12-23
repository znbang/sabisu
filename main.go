package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/debug"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"
)

const Usage = `Windows Service Wrapper.

Usage:
  %v <command> <configuration file>

<command> can be one of:
  -c  --console run as console application
  -t  --start   start the service
  -p  --stop    stop the service
  -e  --restart restart the service
  -i  --install install the service
  -r  --remove  uninstall the service
  -?  --help    print this help message

<configuration file> is the path to config file`

const ActionInstall = "install"
const ActionUninstall = "uninstall"
const ActionStart = "start"
const ActionStop = "stop"
const ActionRestart = "restart"
const ActionHelp = "help"

func getAction() string {
	action := os.Args[1]

	switch action {
	case "-c", "--console", "-s", "--service":
		action = ""
	case "-t", "--start":
		action = ActionStart
	case "-p", "--stop":
		action = ActionStop
	case "-e", "--restart":
		action = ActionRestart
	case "-i", "--install":
		action = ActionInstall
	case "-r", "--remove":
		action = ActionUninstall
	case "-?", "-h", "--help":
		action = ActionHelp
	default:
		action = ActionHelp
	}

	return action
}

func showUsage() {
	exe := os.Args[0]
	ext := filepath.Ext(exe)
	if ext == ".exe" {
		exe = strings.TrimSuffix(exe, ext)
	}
	fmt.Println(fmt.Sprintf(Usage, exe))
	os.Exit(1)
}

func getExeDir() (string, error) {
	exePath, err := os.Executable()
	if err != nil {
		return "", err
	}

	return filepath.Dir(exePath), nil
}

func getAbsPath(path string, isService bool) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}

	if !isService {
		return filepath.Abs(path)
	}

	exeDir, err := getExeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(exeDir, path), nil
}

func toMgrStartType(startType string) uint32 {
	switch startType {
	case StartTypeManual:
		return mgr.StartManual
	case StartTypeDisabled:
		return mgr.StartDisabled
	case StartTypeAuto:
		return mgr.StartAutomatic
	default:
		return mgr.StartAutomatic
	}
}

func installService(m *mgr.Mgr, config *Config, configAbsPath string) error {
	exePath, err := os.Executable()
	if err != nil {
		return err
	}

	s, err := m.OpenService(config.Service.Name)
	if err == nil {
		s.Close()
		return fmt.Errorf("service %s already exists", config.Service.Name)
	}

	serviceType := uint32(windows.SERVICE_WIN32_OWN_PROCESS)
	if config.Service.Interactive {
		serviceType |= uint32(windows.SERVICE_INTERACTIVE_PROCESS)
	}

	displayName := config.Service.DisplayName
	if displayName == "" {
		displayName = config.Service.Name
	}

	mgrCfg := mgr.Config{
		ServiceType: serviceType,
		StartType:   toMgrStartType(config.Service.StartType),
		DisplayName: displayName,
		Description: config.Service.Description,
	}

	s, err = m.CreateService(config.Service.Name, exePath, mgrCfg, "-s", configAbsPath)
	if err != nil {
		return err
	}
	defer s.Close()

	if err := eventlog.InstallAsEventCreate(config.Service.Name, eventlog.Error|eventlog.Warning|eventlog.Info); err != nil {
		if !strings.Contains(err.Error(), "registry key already exists") {
			log.Printf("install eventlog source warning: %v", err)
		}
	}

	return nil
}

func uninstallService(m *mgr.Mgr, name string) error {
	s, err := m.OpenService(name)
	if err != nil {
		return fmt.Errorf("service %s is not installed: %w", name, err)
	}
	defer s.Close()

	if err := s.Delete(); err != nil {
		return err
	}

	if err := eventlog.Remove(name); err != nil {
		log.Printf("remove eventlog source warning: %v", err)
	}

	return nil
}

type serviceClient interface {
	Start(args ...string) error
	Query() (svc.Status, error)
	Control(c svc.Cmd) (svc.Status, error)
}

func startServiceStatus(s serviceClient, name string, timeout time.Duration) error {
	if err := s.Start(); err != nil {
		return fmt.Errorf("could not start service %s: %w", name, err)
	}

	deadline := time.Now().Add(timeout)
	for {
		status, err := s.Query()
		if err != nil {
			return fmt.Errorf("could not query service %s status: %w", name, err)
		}
		if status.State == svc.Running {
			return nil
		}
		if status.State == svc.Stopped {
			if status.Win32ExitCode == uint32(windows.ERROR_SERVICE_SPECIFIC_ERROR) {
				return fmt.Errorf("service %s stopped during start with service-specific exit code %d", name, status.ServiceSpecificExitCode)
			}
			if status.Win32ExitCode != 0 {
				return fmt.Errorf("service %s stopped during start with win32 exit code %d", name, status.Win32ExitCode)
			}
			return fmt.Errorf("service %s stopped during start", name)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for service %s to start", name)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func startService(m *mgr.Mgr, name string) error {
	s, err := m.OpenService(name)
	if err != nil {
		return fmt.Errorf("could not access service %s: %w", name, err)
	}
	defer s.Close()

	return startServiceStatus(s, name, 30*time.Second)
}

func stopServiceStatus(s serviceClient, name string, timeout time.Duration) error {
	status, err := s.Query()
	if err != nil {
		return fmt.Errorf("could not query service %s: %w", name, err)
	}
	if status.State == svc.Stopped {
		return nil
	}

	if status.State != svc.StopPending {
		if _, err = s.Control(svc.Stop); err != nil {
			return fmt.Errorf("could not send stop control to %s: %w", name, err)
		}
	}

	deadline := time.Now().Add(timeout)
	for {
		status, err = s.Query()
		if err != nil {
			return fmt.Errorf("could not query service %s status: %w", name, err)
		}
		if status.State == svc.Stopped {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for service %s to stop", name)
		}
		time.Sleep(300 * time.Millisecond)
	}

	if status.Win32ExitCode == uint32(windows.ERROR_SERVICE_SPECIFIC_ERROR) {
		return fmt.Errorf("service %s stopped with service-specific exit code %d", name, status.ServiceSpecificExitCode)
	} else if status.Win32ExitCode != 0 {
		return fmt.Errorf("service %s stopped with win32 exit code %d", name, status.Win32ExitCode)
	}
	return nil
}

func stopServiceAndWait(m *mgr.Mgr, name string, timeout time.Duration) error {
	s, err := m.OpenService(name)
	if err != nil {
		return fmt.Errorf("could not access service %s: %w", name, err)
	}
	defer s.Close()

	return stopServiceStatus(s, name, timeout)
}

func controlService(config *Config, configAbsPath string, action string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()

	switch action {
	case ActionInstall:
		return installService(m, config, configAbsPath)
	case ActionUninstall:
		return uninstallService(m, config.Service.Name)
	case ActionStart:
		return startService(m, config.Service.Name)
	case ActionStop:
		return stopServiceAndWait(m, config.Service.Name, 30*time.Second)
	case ActionRestart:
		if err := stopServiceAndWait(m, config.Service.Name, 30*time.Second); err != nil {
			return err
		}
		return startService(m, config.Service.Name)
	default:
		return fmt.Errorf("unknown action: %s", action)
	}
}

func main() {
	if len(os.Args) != 3 {
		showUsage()
	}

	// parsing arguments
	action := getAction()
	if action == ActionHelp {
		showUsage()
	}

	isService, err := svc.IsWindowsService()
	if err != nil {
		log.Fatalf("failed to determine if running as service: %v", err)
	}

	// loading config
	configAbsPath, err := getAbsPath(os.Args[2], isService)
	if err != nil {
		log.Fatal(err)
	}

	config, err := loadConfig(configAbsPath)
	if err != nil {
		log.Fatal(err)
	}

	if action != "" {
		if err := controlService(config, configAbsPath, action); err != nil {
			log.Fatal(err)
		}
		return
	}

	exeDir, err := getExeDir()
	if err != nil {
		log.Fatal(err)
	}

	prg := &program{
		configPath: configAbsPath,
		config:     config,
		exeDir:     exeDir,
		isService:  isService,
	}

	if isService {
		elog, elErr := eventlog.Open(config.Service.Name)
		if elErr == nil {
			prg.elog = elog
			defer elog.Close()
		}
		err = svc.Run(config.Service.Name, prg)
		if err != nil {
			prg.logEventError(err)
		}
		return
	}

	if err := debug.Run(config.Service.Name, prg); err != nil {
		var errno syscall.Errno
		if errors.As(err, &errno) && errno != 0 {
			os.Exit(int(errno))
		}
		log.Fatal(err)
	}
}
