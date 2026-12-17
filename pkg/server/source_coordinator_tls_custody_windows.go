package server

import (
	"bytes"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The private key is provisioned under the task account via user-scope DPAPI;
// neither an unencrypted bundle nor a PIN/password fallback is accepted.
func unsealCoordinatorClientIdentity(encrypted []byte) ([]byte, error) {
	input := windows.DataBlob{Size: uint32(len(encrypted)), Data: &encrypted[0]}
	var output windows.DataBlob
	err := windows.CryptUnprotectData(&input, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &output)
	runtime.KeepAlive(encrypted)
	if err != nil {
		return nil, errCoordinatorProducer
	}
	if output.Data == nil {
		return nil, errCoordinatorProducer
	}
	defer windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(output.Data))))
	plaintext := unsafe.Slice(output.Data, int(output.Size))
	defer clear(plaintext)
	if len(plaintext) < 1 || len(plaintext) > coordinatorCredentialLimit {
		return nil, errCoordinatorProducer
	}
	return bytes.Clone(plaintext), nil
}
