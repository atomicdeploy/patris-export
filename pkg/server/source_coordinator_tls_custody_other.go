//go:build !windows

package server

func unsealCoordinatorClientIdentity(_ []byte) ([]byte, error) {
	return nil, errCoordinatorProducer
}
