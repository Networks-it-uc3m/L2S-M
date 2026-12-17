package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const ccipsRequestTimeout = 30 * time.Second
const ccipsPendingTimeout = 2 * ccipsRequestTimeout

func ccipsRetryDelay(attempts int) time.Duration {
	delay := 30 * time.Second
	for i := 1; i < attempts && delay < 5*time.Minute; i++ {
		delay *= 2
	}
	if delay > 5*time.Minute {
		return 5 * time.Minute
	}
	return delay
}
func ccipsCreated(t StoredTunnel) bool { return t.State == "Created" && t.ID != "" }
func ccipsNow(now func() time.Time) time.Time {
	if now != nil {
		return now()
	}
	return time.Now()
}

type ccipsTunnelStore struct {
	client.Client
	reader client.Reader
	scheme *runtime.Scheme
	owner  client.Object
	name   string
}

func (s ccipsTunnelStore) load(ctx context.Context) (*corev1.ConfigMap, StoredTunnelMap, error) {
	cm := &corev1.ConfigMap{}
	reader := s.reader
	if reader == nil {
		reader = s.Client
	}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: s.owner.GetNamespace(), Name: s.name}, cm); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, nil, err
		}
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: s.name, Namespace: s.owner.GetNamespace()}}, StoredTunnelMap{}, nil
	}
	if controller := metav1.GetControllerOf(cm); controller != nil && controller.UID != s.owner.GetUID() {
		return nil, nil, fmt.Errorf("tunnel ConfigMap %s belongs to a different recipe", s.name)
	}
	tunnels := StoredTunnelMap{}
	if raw := cm.Data["tunnels.json"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &tunnels); err != nil {
			return nil, nil, err
		}
	}
	return cm, tunnels, nil
}
func (s ccipsTunnelStore) save(ctx context.Context, cm *corev1.ConfigMap, tunnels StoredTunnelMap) error {
	raw, err := json.MarshalIndent(tunnels, "", "  ")
	if err != nil {
		return err
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data["tunnels.json"] = string(raw)
	if err := controllerutil.SetControllerReference(s.owner, cm, s.scheme); err != nil {
		return err
	}
	if cm.ResourceVersion == "" {
		return s.Create(ctx, cm)
	}
	return s.Update(ctx, cm)
}
func (s ccipsTunnelStore) mutate(ctx context.Context, key string, change func(StoredTunnel) (StoredTunnel, bool, error)) error {
	return retry.OnError(retry.DefaultRetry, func(err error) bool { return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) }, func() error {
		cm, tunnels, err := s.load(ctx)
		if err != nil {
			return err
		}
		next, changed, err := change(tunnels[key])
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		tunnels[key] = next
		return s.save(ctx, cm, tunnels)
	})
}

// claim is a resourceVersion-protected attempt lease. A restart or early
// reconcile cannot permanently suppress a Pending/Failed entry or retry early.
func (s ccipsTunnelStore) claim(ctx context.Context, key, a, b, requestKey string, now time.Time) (StoredTunnel, time.Duration, error) {
	var attempt StoredTunnel
	var wait time.Duration
	err := s.mutate(ctx, key, func(existing StoredTunnel) (StoredTunnel, bool, error) {
		attempt = StoredTunnel{}
		wait = 0
		if ccipsCreated(existing) {
			return existing, false, nil
		}
		if existing.State == "Pending" && existing.NextAttemptAt == nil {
			// Old Pending entries have no way to distinguish an active request from a
			// crash. Persist a bounded recovery delay on first observation.
			existing.State = "Failed"
			existing.CreationOutcome = ccipsOutcomeUnknown
			existing.LastError = "recovering legacy Pending entry without an attempt deadline"
			due := metav1.NewTime(now.Add(ccipsRetryDelay(existing.Attempts)))
			existing.NextAttemptAt = &due
			wait = due.Sub(now)
			return existing, true, nil
		}
		if existing.NextAttemptAt != nil && now.Before(existing.NextAttemptAt.Time) {
			wait = existing.NextAttemptAt.Sub(now)
			return existing, false, nil
		}
		outcome := existing.CreationOutcome
		if existing.State == "Pending" || outcome == "" {
			outcome = ccipsOutcomeUnknown
			if reflect.DeepEqual(existing, StoredTunnel{}) {
				outcome = ccipsOutcomeNotCreated
			}
		}
		started, due := metav1.NewTime(now), metav1.NewTime(now.Add(ccipsPendingTimeout))
		attempt = StoredTunnel{EndpointA: a, EndpointB: b, State: "Pending", CreationOutcome: outcome, Attempts: existing.Attempts + 1, AttemptID: string(uuid.NewUUID()), RequestKey: requestKey, LastAttemptAt: &started, NextAttemptAt: &due}
		return attempt, true, nil
	})
	return attempt, wait, err
}
func (s ccipsTunnelStore) finish(ctx context.Context, key string, attempt StoredTunnel, id string, failure error, now time.Time) error {
	return s.mutate(ctx, key, func(current StoredTunnel) (StoredTunnel, bool, error) {
		if ccipsCreated(current) && current.ID == id {
			return current, false, nil
		}
		if current.AttemptID != attempt.AttemptID {
			return current, false, fmt.Errorf("CCIPS attempt changed while saving result for %s", key)
		}
		current.AttemptID = ""
		if failure != nil {
			current.State = "Failed"
			var rejected *ccipsNoTunnelError
			if !errors.As(failure, &rejected) || current.CreationOutcome != ccipsOutcomeNotCreated {
				current.CreationOutcome = ccipsOutcomeUnknown
			}
			current.LastError = failure.Error()
			if len(current.LastError) > 2048 {
				current.LastError = current.LastError[:2048]
			}
			due := metav1.NewTime(now.Add(ccipsRetryDelay(current.Attempts)))
			current.NextAttemptAt = &due
		} else {
			current.State = "Created"
			current.CreationOutcome = "Created"
			current.ID = id
			current.LastError = ""
			current.NextAttemptAt = nil
		}
		return current, true, nil
	})
}
func (s ccipsTunnelStore) createTunnel(ctx context.Context, a, b, url string, payload TunnelRequest, now func() time.Time, log logr.Logger) (time.Duration, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	key := tunnelKey(a, b)
	// Stable across retries of the same recipe/tunnel/payload. This header only
	// prevents remote duplicates if the CCIPS API implements idempotency support.
	requestKey := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%s/%s/%s", s.owner.GetUID(), s.owner.GetNamespace(), s.name, key, url, raw))))
	attempt, wait, err := s.claim(ctx, key, a, b, requestKey, ccipsNow(now))
	if err != nil {
		return 0, err
	}
	if attempt.AttemptID == "" {
		return wait, nil
	}
	var id string
	var failure error
	// Persisting Pending before this fresh owner check closes the race where
	// deletion sees no entries while another reconciler is about to POST.
	currentOwner := s.owner.DeepCopyObject().(client.Object)
	reader := s.reader
	if reader == nil {
		reader = s.Client
	}
	ownerErr := reader.Get(ctx, client.ObjectKeyFromObject(s.owner), currentOwner)
	if ownerErr == nil && (currentOwner.GetDeletionTimestamp() != nil || currentOwner.GetUID() != s.owner.GetUID()) {
		ownerErr = fmt.Errorf("recipe is deleting or has been replaced")
	}
	if ownerErr != nil {
		failure = &ccipsNoTunnelError{ownerErr}
	} else {
		id, failure = postCcipsTunnel(ctx, url, raw, requestKey)
	}
	if err := s.finish(ctx, key, attempt, id, failure, ccipsNow(now)); err != nil {
		return 0, err
	}
	if failure != nil {
		delay := ccipsRetryDelay(attempt.Attempts)
		log.Error(failure, "CCIPS tunnel creation failed; retry scheduled", "tunnel", key, "attempt", attempt.Attempts, "retryAfter", delay)
		return delay, nil
	}
	log.Info("CCIPS tunnel created", "tunnel", key, "id", id, "attempt", attempt.Attempts)
	return 0, nil
}
func postCcipsTunnel(ctx context.Context, url string, raw []byte, requestKey string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return "", &ccipsNoTunnelError{err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Idempotency-Key", requestKey)
	response, err := (&http.Client{Timeout: ccipsRequestTimeout}).Do(req)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64*1024+1))
	if err != nil {
		return "", err
	}
	if len(body) > 64*1024 {
		return "", fmt.Errorf("CCIPS response exceeded 64 KiB")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		failure := fmt.Errorf("CCIPS returned HTTP %d: %s", response.StatusCode, body)
		// Explicit rejection responses establish non-creation for this attempt.
		// Timeouts, conflicts, server errors and invalid success responses do not.
		switch response.StatusCode {
		case 400, 401, 403, 404, 405, 413, 415, 422:
			return "", &ccipsNoTunnelError{failure}
		}
		return "", failure
	}
	// CCIPS returns a JSON string ID; retain compatibility with object responses.
	var result CreateTunnelResponse
	trimmed := bytes.TrimSpace(body)
	var decodeErr error
	if len(trimmed) > 0 && trimmed[0] == '"' {
		decodeErr = json.Unmarshal(trimmed, &result.ID)
	} else {
		decodeErr = json.Unmarshal(trimmed, &result)
	}
	if decodeErr != nil {
		return "", fmt.Errorf("invalid CCIPS creation response: %w", decodeErr)
	}
	if strings.TrimSpace(result.ID) == "" {
		return "", fmt.Errorf("CCIPS creation response missing tunnel id")
	}
	return result.ID, nil
}

// Only used when the POST was not sent or CCIPS explicitly rejected it. Earlier
// uncertain attempts remain uncertain even if a subsequent retry is rejected.
type ccipsNoTunnelError struct{ cause error }

func (e *ccipsNoTunnelError) Error() string { return e.cause.Error() }
func (e *ccipsNoTunnelError) Unwrap() error { return e.cause }
