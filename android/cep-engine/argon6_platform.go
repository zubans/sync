package cepcore

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"cep/argon4/v6"
)

// DeviceKeys реализуется Keystore: возвращаются только публичный ключ и подписи.
type DeviceKeys interface {
	PublicKey(keyID string) ([]byte, error)
	SignDigest(keyID string, digest []byte) ([]byte, error)
	LoadState(keyID string) ([]byte, error)
	SaveState(keyID string, state []byte) error
}

type hardwareContextKey struct{}
type hardwareContext struct {
	keys    DeviceKeys
	mu      sync.Mutex
	clients []*v6.PlatformClient
}

func (h *hardwareContext) changed() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.clients {
		c.NetworkChanged()
	}
}
func (h *hardwareContext) add(c *v6.PlatformClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clients = append(h.clients, c)
}

func CreateDeviceRequest(bundleJSON, keyID string, keys DeviceKeys) (string, error) {
	var bundle v6.Bundle
	if err := json.Unmarshal([]byte(bundleJSON), &bundle); err != nil {
		return "", err
	}
	request, err := v6.NewEnrollment(keys, keyID, bundle, time.Now())
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(request)
	return string(raw), err
}
func ImportDeviceState(stateJSON, keyID string, keys DeviceKeys) error {
	return v6.ImportPlatformState(keys, keyID, []byte(stateJSON))
}
func StartWithKeys(planJSON, workDir string, p Platform, keys DeviceKeys) (*Service, error) {
	return startWithKeys(planJSON, workDir, p, keys)
}
func withHardware(ctx context.Context, h *hardwareContext) context.Context {
	return context.WithValue(ctx, hardwareContextKey{}, h)
}
