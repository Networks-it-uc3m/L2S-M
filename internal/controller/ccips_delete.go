package controller

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/client-go/util/retry"
)

const ccipsOutcomeNotCreated = "NotCreated"
const ccipsOutcomeUnknown = "Unknown"

// An empty ID is not proof that no remote tunnel exists. Only a recorded,
// definitive rejection with no earlier uncertain attempt permits local cleanup.
func ccipsDefinitelyNotCreated(tunnel StoredTunnel) bool {
	return tunnel.ID == "" && tunnel.State == "Failed" && tunnel.CreationOutcome == ccipsOutcomeNotCreated
}

func (s ccipsTunnelStore) removeDeleted(ctx context.Context, key string, expected StoredTunnel) (bool, error) {
	done := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cm, tunnels, err := s.load(ctx)
		if err != nil {
			return err
		}
		current, exists := tunnels[key]
		if !exists {
			done = len(tunnels) == 0
			return nil
		}
		// A concurrent create/completion must not be discarded using an old DELETE
		// acknowledgement or a stale NotCreated decision.
		if !reflect.DeepEqual(current, expected) {
			return fmt.Errorf("tunnel %s changed during deletion; retaining its entry for reconciliation", key)
		}
		delete(tunnels, key)
		if err := s.save(ctx, cm, tunnels); err != nil {
			return err
		}
		done = len(tunnels) == 0
		return nil
	})
	return done, err
}
func (s ccipsTunnelStore) deleteOne(ctx context.Context, controllerIP string, log logr.Logger) (bool, error) {
	_, tunnels, err := s.load(ctx)
	if err != nil {
		return false, err
	}
	if len(tunnels) == 0 {
		return true, nil
	}
	keys := make([]string, 0, len(tunnels))
	for key := range tunnels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var unresolved []string
	for _, key := range keys {
		tunnel := tunnels[key]
		if tunnel.ID == "" {
			if ccipsDefinitelyNotCreated(tunnel) {
				return s.removeDeleted(ctx, key, tunnel)
			}
			unresolved = append(unresolved, key)
			continue // Still clean up known remote IDs while other entries await recovery.
		}
		url := fmt.Sprintf("http://%s:5000/ccips/%s", controllerIP, tunnel.ID)
		if err := deleteCcipsTunnel(ctx, url); err != nil {
			return false, err
		}
		log.Info("CCIPS tunnel deleted or already absent", "tunnel", key, "id", tunnel.ID)
		return s.removeDeleted(ctx, key, tunnel)
	}
	return false, fmt.Errorf("CCIPS cleanup blocked: tunnels %s have no remote ID and creation may have succeeded (or is still pending); retaining ConfigMap entries and finalizer until their IDs or confirmed non-creation are recovered", strings.Join(unresolved, ", "))
}
func deleteCcipsTunnel(ctx context.Context, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	// A previous DELETE may have succeeded before its response or the subsequent
	// ConfigMap write was lost. Absent IDs complete that retry idempotently.
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return nil
	}
	if readErr != nil {
		return readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("delete failed with status %d: %s", resp.StatusCode, body)
	}
	return nil
}
