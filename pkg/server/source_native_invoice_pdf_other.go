//go:build !windows

package server

import (
	"errors"
	"os"
)

func nativePDFLocalVolume(string) bool { return true }

func nativePDFRegularPath(info os.FileInfo) bool { return info.Mode()&os.ModeSymlink == 0 }

func openNativePDFStableWithLinkPolicy(path string, _ bool) (*os.File, error) { return os.Open(path) }

func ensurePrivateNativePDFDirectory(path string) error {
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if !nativePDFDirectDirectory(path) || !nativePDFPrivate(path, true) {
		return errNativeInvoicePDF
	}
	return nil
}

func nativePDFPrivate(path string, directory bool) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() == directory && nativePDFRegularPath(info) &&
		(directory || info.Mode().IsRegular()) && info.Mode().Perm()&0077 == 0
}

func finishNewNativePDF(source, destination string) error {
	if err := os.Link(source, destination); err != nil {
		return err
	}
	return os.Remove(source)
}
