//go:build windows

package proc

import (
	"fmt"
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modntdll            = windows.NewLazySystemDLL("ntdll.dll")
	procNtResumeProcess = modntdll.NewProc("NtResumeProcess")
)

// startTree starts cmd inside a fresh job object, suspended, and resumes it
// once it is assigned.
//
// The job object carries JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, so the tree ends
// when the handle closes as well as on an explicit TerminateJobObject. The
// bridge is itself often running inside a job (a supervisor, a terminal, a
// service host puts it there), and Windows 8 and later allow a nested job, so
// AssignProcessToJobObject succeeds in that case too. It still fails for a
// pre-Windows 8 job, and that failure is reported rather than swallowed:
// a tree that could not be established would leave children behind.
func startTree(t *Tree, cmd *exec.Cmd) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("a process tree could not be created: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return fmt.Errorf("the process tree could not be configured: %w", err)
	}

	cmd.SysProcAttr = &windows.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return err
	}

	// PROCESS_SUSPEND_RESUME is what the resume needs; the quota and terminate
	// rights are what AssignProcessToJobObject needs. A handle opened without
	// the first fails the resume with STATUS_ACCESS_DENIED.
	h, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_SUSPEND_RESUME,
		false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = cmd.Process.Kill()
		windows.CloseHandle(job)
		return fmt.Errorf("the started process could not be opened: %w", err)
	}
	if err := windows.AssignProcessToJobObject(job, h); err != nil {
		_ = cmd.Process.Kill()
		windows.CloseHandle(h)
		windows.CloseHandle(job)
		return fmt.Errorf("the process could not be placed in a tree: %w", err)
	}
	// The process is inside the tree now, so it is safe to let it run.
	if err := resumeProcess(h); err != nil {
		_ = windows.TerminateJobObject(job, 1)
		windows.CloseHandle(h)
		windows.CloseHandle(job)
		return fmt.Errorf("the started process could not be resumed: %w", err)
	}
	windows.CloseHandle(h)

	t.kill = func() error { return windows.TerminateJobObject(job, 1) }
	t.close = func() error { return windows.CloseHandle(job) }
	return nil
}

// resumeProcess resumes a suspended process. NtResumeProcess resumes every
// thread in one call, so a process created suspended is resumed exactly once
// without enumerating threads.
func resumeProcess(h windows.Handle) error {
	r1, _, e1 := procNtResumeProcess.Call(uintptr(h))
	if r1 != 0 {
		return fmt.Errorf("NtResumeProcess status 0x%x (%v)", r1, e1)
	}
	return nil
}
