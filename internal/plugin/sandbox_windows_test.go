//go:build windows

package plugin

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func queryJobExtendedLimits(t *testing.T, job windows.Handle) windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION {
	t.Helper()
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	require.NoError(t, windows.QueryInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
		nil,
	))
	return info
}

func queryJobCPURateControl(t *testing.T, job windows.Handle) jobObjectCPURateControlInformation {
	t.Helper()
	var info jobObjectCPURateControlInformation
	require.NoError(t, windows.QueryInformationJobObject(
		job,
		windows.JobObjectCpuRateControlInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
		nil,
	))
	return info
}

func TestApplyResourceLimitsConfiguresJobObject(t *testing.T) {
	cmd := exec.Command("cmd.exe", "/c", "exit", "0")
	require.NoError(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	cfg := SandboxConfig{
		MemoryLimit:  64 * 1024 * 1024,
		CPUQuota:     50 * time.Millisecond, // 0.5 core
		MaxProcesses: 4,
	}
	h := applyResourceLimits(cmd.Process, cfg)
	require.NotZero(t, h.job)
	defer cleanupResources(cmd.Process, h)

	limits := queryJobExtendedLimits(t, windows.Handle(h.job))
	assert.Equal(t,
		uint32(windows.JOB_OBJECT_LIMIT_JOB_MEMORY|
			windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS|
			windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE),
		limits.BasicLimitInformation.LimitFlags)
	assert.Equal(t, uintptr(64*1024*1024), limits.JobMemoryLimit)
	assert.Equal(t, uint32(4), limits.BasicLimitInformation.ActiveProcessLimit)

	cpu := queryJobCPURateControl(t, windows.Handle(h.job))
	assert.Equal(t,
		uint32(jobObjectCPURateControlEnable|jobObjectCPURateControlMinMaxRate),
		cpu.ControlFlags)
	assert.Equal(t, uint16(5000), cpu.MaxRate)
	assert.Equal(t, uint16(1), cpu.MinRate)
}

func TestApplyResourceLimitsNoLimitsReturnsZeroHandle(t *testing.T) {
	cmd := exec.Command("cmd.exe", "/c", "exit", "0")
	require.NoError(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	h := applyResourceLimits(cmd.Process, SandboxConfig{})
	assert.Zero(t, h.job)
}

func TestApplyResourceLimitsNilProcessReturnsZeroHandle(t *testing.T) {
	h := applyResourceLimits(nil, SandboxConfig{MemoryLimit: 1024})
	assert.Zero(t, h.job)
}

func TestCleanupResourcesClosesJobObject(t *testing.T) {
	cmd := exec.Command("cmd.exe", "/c", "exit", "0")
	require.NoError(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	h := applyResourceLimits(cmd.Process, SandboxConfig{
		MemoryLimit: 64 * 1024 * 1024,
	})
	require.NotZero(t, h.job)

	cleanupResources(cmd.Process, h)
	assert.Error(t, windows.QueryInformationJobObject(
		windows.Handle(h.job),
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{})),
		uint32(unsafe.Sizeof(windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{})),
		nil,
	))
}

func TestSetJobCPURateControlClampsRate(t *testing.T) {
	job, err := windows.CreateJobObject(nil, nil)
	require.NoError(t, err)
	defer func() { _ = windows.CloseHandle(job) }()

	require.NoError(t, setJobCPURateControl(job, 10*time.Second))
	assert.Equal(t, uint16(10000), queryJobCPURateControl(t, job).MaxRate)

	require.NoError(t, setJobCPURateControl(job, 1*time.Nanosecond))
	assert.Equal(t, uint16(100), queryJobCPURateControl(t, job).MaxRate)
}

func TestSandboxStopReleasesJobObject(t *testing.T) {
	bin := writeScript(t, "sleep 5")
	cfg := DefaultSandboxConfig()
	cfg.MemoryLimit = 64 * 1024 * 1024
	cfg.MaxProcesses = 4

	sb := NewSandbox("job-release", bin, nil, nil, cfg, nil)
	require.NoError(t, sb.Start(context.Background()))
	require.NotZero(t, sb.resource.job)

	require.NoError(t, sb.Stop(5*time.Second))
	assert.Zero(t, sb.resource.job)
}

func TestSandboxRestartReplacesJobObject(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "restarted.marker")
	// First invocation creates the marker and exits 1; the
	// replacement sees the marker and stays alive, so the test can
	// observe the new generation instead of racing its instant
	// second crash.
	body := `if not "%PLUGIN_RESTART_MARKER%"=="" if exist "%PLUGIN_RESTART_MARKER%" (ping -n 6 127.0.0.1 >nul) else (echo. > "%PLUGIN_RESTART_MARKER%" & exit 1)`
	bin := writeScript(t, body)
	cfg := DefaultSandboxConfig()
	cfg.MemoryLimit = 64 * 1024 * 1024
	cfg.MaxRestarts = 1
	cfg.RestartDelay = 10 * time.Millisecond

	sb := NewSandbox("job-restart", bin, nil,
		AppendHostEnv([]string{"PLUGIN_RESTART_MARKER=" + marker}), cfg, nil)
	require.NoError(t, sb.Start(context.Background()))
	oldJob := sb.resource.job
	require.NotZero(t, oldJob)

	require.Eventually(t, func() bool {
		sb.mu.Lock()
		defer sb.mu.Unlock()
		return sb.CrashCount() >= 1 && sb.resource.job != 0
	}, 20*time.Second, 20*time.Millisecond,
		"the sandbox should restart the crashing plugin")

	sb.mu.Lock()
	newJob := sb.resource.job
	sb.mu.Unlock()
	require.NotZero(t, newJob)
	require.NotEqual(t, oldJob, newJob)

	assert.Error(t, windows.QueryInformationJobObject(
		windows.Handle(oldJob),
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{})),
		uint32(unsafe.Sizeof(windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{})),
		nil,
	), "the previous generation's job object must be closed before restart")

	require.NoError(t, sb.Stop(5*time.Second))
	assert.Zero(t, sb.resource.job)
}

func TestJobMemoryLimitTerminatesProcess(t *testing.T) {
	powershell, err := exec.LookPath("powershell")
	if err != nil {
		t.Skip("powershell unavailable — cannot exercise the job memory limit")
	}

	cmd := exec.Command(powershell, "-NoProfile", "-Command",
		"$a = New-Object byte[] 128MB; Start-Sleep -Seconds 10")
	require.NoError(t, cmd.Start())

	h := applyResourceLimits(cmd.Process, SandboxConfig{
		MemoryLimit: 16 * 1024 * 1024,
	})
	require.NotZero(t, h.job)
	defer cleanupResources(cmd.Process, h)

	waitErr := cmd.Wait()
	require.Error(t, waitErr, "the job memory limit must terminate the allocation")
	var exitErr *exec.ExitError
	require.ErrorAs(t, waitErr, &exitErr)
	assert.NotZero(t, exitErr.ExitCode())
}

func TestSandboxConfigMaxProcessesDefaultsToUnlimited(t *testing.T) {
	assert.Zero(t, DefaultSandboxConfig().MaxProcesses)
}
