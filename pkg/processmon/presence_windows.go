package processmon

import (
	"context"
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// IsProcessRunningContext checks the Windows process snapshot by executable
// name. It does not need permission to open another user's process.
func IsProcessRunningContext(ctx context.Context, name string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ProcessEntry32{}
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if processNameMatches(windows.UTF16ToString(entry.ExeFile[:]), name) {
			return true, nil
		}
	}
	if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return false, ctx.Err()
	}
	return false, err
}
