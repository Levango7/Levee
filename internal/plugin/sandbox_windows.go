//go:build windows

// sandbox_windows.go implements per-plugin resource limits with
// Windows Job Objects. The job object owns the plugin process (and
// any children it spawns) and enforces memory, CPU-rate and active
// process limits; JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE guarantees the
// whole process tree is torn down when the sandbox releases the job
// handle.
//
// Limits are applied best-effort after cmd.Start: on any failure the
// job object is closed and the wall-clock timeout remains the safety
// net, matching the Linux cgroup fallback contract.
package plugin

import (
	"fmt"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/nexus/levee/internal/log"
)

const (
	jobObjectCPURateControlEnable     = 0x1
	jobObjectCPURateControlMinMaxRate = 0x10
)

// jobObjectCPURateControlInformation mirrors
// JOBOBJECT_CPU_RATE_CONTROL_INFORMATION for the MIN_MAX_RATE layout:
// ControlFlags followed by the MinRate/MaxRate WORD pair.
type jobObjectCPURateControlInformation struct {
	ControlFlags uint32
	MinRate      uint16
	MaxRate      uint16
}

// applyResourceLimits places the plugin process under a job object
// with the configured memory, CPU-rate and active-process limits.
// It never fails the caller: on any error it logs, closes the job
// object and leaves the wall-clock timeout as the remaining safety
// net.
func applyResourceLimits(p *os.Process, cfg SandboxConfig) resourceHandle {
	if p == nil {
		return resourceHandle{}
	}
	if cfg.MemoryLimit <= 0 && cfg.CPUQuota <= 0 && cfg.MaxProcesses <= 0 {
		return resourceHandle{}
	}

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		log.Warn("plugin sandbox: create job object failed",
			"pid", p.Pid, "error", err.Error())
		return resourceHandle{}
	}

	var limitInfo windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limitFlags := uint32(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE)
	if cfg.MemoryLimit > 0 {
		limitFlags |= windows.JOB_OBJECT_LIMIT_JOB_MEMORY
		limitInfo.JobMemoryLimit = uintptr(cfg.MemoryLimit)
	}
	if cfg.MaxProcesses > 0 {
		limitFlags |= windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS
		limitInfo.BasicLimitInformation.ActiveProcessLimit = uint32(cfg.MaxProcesses)
	}
	limitInfo.BasicLimitInformation.LimitFlags = limitFlags

	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limitInfo)),
		uint32(unsafe.Sizeof(limitInfo)),
	); err != nil {
		log.Warn("plugin sandbox: set job limits failed",
			"pid", p.Pid, "error", err.Error())
		_ = windows.CloseHandle(job)
		return resourceHandle{}
	}

	if cfg.CPUQuota > 0 {
		if err := setJobCPURateControl(job, cfg.CPUQuota); err != nil {
			log.Warn("plugin sandbox: set job CPU rate failed",
				"pid", p.Pid, "error", err.Error())
			_ = windows.CloseHandle(job)
			return resourceHandle{}
		}
	}

	process, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(p.Pid))
	if err != nil {
		log.Warn("plugin sandbox: open plugin process for job failed",
			"pid", p.Pid, "error", err.Error())
		_ = windows.CloseHandle(job)
		return resourceHandle{}
	}
	defer func() { _ = windows.CloseHandle(process) }()

	if err := windows.AssignProcessToJobObject(job, process); err != nil {
		log.Warn("plugin sandbox: assign process to job failed",
			"pid", p.Pid, "error", err.Error())
		_ = windows.CloseHandle(job)
		return resourceHandle{}
	}

	return resourceHandle{job: uintptr(job)}
}

// setJobCPURateControl maps SandboxConfig.CPUQuota (CPU time per
// 100ms period, where 100ms is one core) to a Job Object maximum CPU
// rate. Windows expresses the rate as a percentage times 100, so a
// 250ms quota becomes 25000 (250%). Rates below 1% are raised to 100
// (1%) and above 100 cores are capped at 10000 (10000%).
func setJobCPURateControl(job windows.Handle, quota time.Duration) error {
	rate := uint32(quota.Milliseconds()) * 100
	if rate < 100 {
		rate = 100
	}
	if rate > 10000 {
		rate = 10000
	}

	info := jobObjectCPURateControlInformation{
		ControlFlags: jobObjectCPURateControlEnable | jobObjectCPURateControlMinMaxRate,
		MinRate:      1,
		MaxRate:      uint16(rate),
	}
	_, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectCpuRateControlInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
	return err
}

// cleanupResources closes the job object. Because the job was created
// with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, closing the last handle
// also terminates any plugin children still alive.
func cleanupResources(_ *os.Process, h resourceHandle) {
	if h.job != 0 {
		_ = windows.CloseHandle(windows.Handle(h.job))
	}
}

// doTerminate asks the process to exit on Windows. Windows has no
// SIGTERM equivalent; we use TerminateProcess with exit code 0 to
// signal a graceful request (the process cannot distinguish this
// from a hard kill, but the caller's grace period provides the
// back-off).
func doTerminate(p *os.Process) error {
	if p == nil {
		return nil
	}
	dll := windows.NewLazySystemDLL("kernel32.dll")
	proc := dll.NewProc("TerminateProcess")
	handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(p.Pid))
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	r1, _, e1 := proc.Call(uintptr(handle), 0)
	if r1 == 0 {
		return fmt.Errorf("TerminateProcess: %w", e1)
	}
	return nil
}

// doKill forcefully kills the process on Windows. If the process has
// already exited, p.Kill() returns "invalid argument" (or a similar
// os.SyscallError wrapping ERROR_INVALID_PARAMETER); we treat that
// as success so that Stop remains idempotent when the child exits on
// its own before Stop escalates to the hard kill.
func doKill(p *os.Process) error {
	if p == nil {
		return nil
	}
	err := p.Kill()
	if err == nil {
		return nil
	}
	// Windows returns "invalid argument" (ERROR_INVALID_PARAMETER) or
	// "The operation could not be completed" when the process has
	// already exited. Probe the process state and, if it is gone,
	// swallow the error so callers see Stop as idempotent.
	if isProcessAlive(p.Pid) {
		return err
	}
	return nil
}

// stillActive is the exit code Windows reports for a process that
// has not yet exited. It is documented as STILL_ACTIVE (259) in the
// Win32 API.
const stillActive = 259

// processQueryLimitedInformation is the Win32 access mask for querying
// a process's exit code without requiring full query access. It is
// defined here because the syscall package does not expose it on all
// supported Go versions. The value 0x1000 is
// PROCESS_QUERY_LIMITED_INFORMATION (available on Windows Vista+).
const processQueryLimitedInformation = 0x1000

// isProcessAlive reports whether the process with the given pid is
// still running. It opens the process for limited query access and
// reads its exit code: when the code equals STILL_ACTIVE the process
// is running. Any failure to open or query the process is treated as
// "not alive" so callers fall through to the idempotent success path.
func isProcessAlive(pid int) bool {
	handle, err := windows.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	var exitCode uint32
	if err := windows.GetExitCodeProcess(handle, &exitCode); err != nil {
		return false
	}
	return exitCode == stillActive
}
