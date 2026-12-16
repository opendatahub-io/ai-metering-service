package store

import (
	"errors"
	"fmt"
	"testing"
)

func TestStoreError_IsMatchesByCode(t *testing.T) {
	err := NewErrNotFound("budget not found")
	if !errors.Is(err, ErrNotFound) {
		t.Error("NewErrNotFound should match ErrNotFound sentinel")
	}
	if errors.Is(err, ErrInternal) {
		t.Error("NewErrNotFound should not match ErrInternal")
	}
}

func TestStoreError_WrapPreservesCause(t *testing.T) {
	cause := fmt.Errorf("connection refused")
	err := NewErrInternal("list rates", cause)

	if !errors.Is(err, ErrInternal) {
		t.Error("NewErrInternal should match ErrInternal sentinel")
	}
	if err.Message() != "list rates" {
		t.Errorf("message = %q, want %q", err.Message(), "list rates")
	}
	got := err.Cause()
	if got == nil {
		t.Fatal("Cause returned nil, want the original cause")
	}
	if got.Error() != "connection refused" {
		t.Errorf("cause = %q, want %q", got.Error(), "connection refused")
	}
}

func TestStoreError_WrapNotFoundPreservesCause(t *testing.T) {
	cause := fmt.Errorf("sql: no rows")
	err := NewErrNotFound("rate not found", cause)

	if !errors.Is(err, ErrNotFound) {
		t.Error("NewErrNotFound should match ErrNotFound sentinel")
	}
	if err.Cause() != cause {
		t.Error("Cause should return the original cause")
	}
}

func TestStoreError_NoCausReturnsNil(t *testing.T) {
	err := NewErrInternal("validation failure")
	if err.Cause() != nil {
		t.Error("Cause should return nil when no cause is set")
	}
}

func TestStoreError_SentinelCauseNil(t *testing.T) {
	if ErrNotFound.Cause() != nil {
		t.Error("sentinel ErrNotFound should have nil cause")
	}
}

func TestStoreError_ErrorString(t *testing.T) {
	if ErrNotFound.Error() != "not_found" {
		t.Errorf("sentinel error string = %q, want %q", ErrNotFound.Error(), "not_found")
	}
	err := NewErrInternal("scan failed")
	if err.Error() != "internal: scan failed" {
		t.Errorf("error string = %q, want %q", err.Error(), "internal: scan failed")
	}
}
