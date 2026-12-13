package server

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func nativePDFLocalVolume(path string) bool {
	v := filepath.VolumeName(path)
	return len(v) == 2 && v[1] == ':'
}

func nativePDFRegularPath(info os.FileInfo) bool {
	fs, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && fs.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

func openNativePDFStableWithLinkPolicy(path string, allowArchivedLinks bool) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	// Permit other readers, exclude writers and rename/delete while reading.
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil || info.NumberOfLinks == 0 ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		_ = windows.CloseHandle(h)
		return nil, errNativeInvoicePDF
	}
	if info.NumberOfLinks != 1 && !allowArchivedLinks {
		_ = windows.CloseHandle(h)
		return nil, errNativeInvoicePDFLinked
	}
	return os.NewFile(uintptr(h), path), nil
}

func ensurePrivateNativePDFDirectory(path string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return errNativeInvoicePDF
	}
	sid := user.User.Sid.String()
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;" + sid + ")")
	if err != nil {
		return errNativeInvoicePDF
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return errNativeInvoicePDF
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	if err := windows.CreateDirectory(p, sa); err != nil && err != windows.ERROR_ALREADY_EXISTS {
		return errNativeInvoicePDF
	}
	if !nativePDFDirectDirectory(path) || !nativePDFPrivate(path, true) {
		return errNativeInvoicePDF
	}
	return nil
}

func nativePDFPrivate(path string, directory bool) bool {
	info, err := os.Lstat(path)
	if err != nil || info.IsDir() != directory || !nativePDFRegularPath(info) || (!directory && !info.Mode().IsRegular()) {
		return false
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return false
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.Equals(user.User.Sid) {
		return false
	}
	flags, _, err := sd.Control()
	if err != nil || (directory && flags&windows.SE_DACL_PROTECTED == 0) {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount != 2 {
		return false
	}
	seenUser, seenSystem := false, false
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil || ace == nil ||
			ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE ||
			(directory && ace.Header.AceFlags&(windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE) !=
				windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE) {
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		switch {
		case !seenUser && sid.Equals(user.User.Sid):
			seenUser = true
		case !seenSystem && sid.Equals(system):
			seenSystem = true
		default:
			return false
		}
	}
	return seenUser && seenSystem
}

func finishNewNativePDF(source, destination string) error {
	from, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(destination)
	if err != nil {
		return err
	}
	// Deliberately omit MOVEFILE_REPLACE_EXISTING.
	return windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH)
}
