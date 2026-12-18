package main

import (
	"errors"
	"net/http"
	"testing"
)

func TestReadBodyStatusCode(t *testing.T) {
	if readBodyStatusCode(errors.New("random")) != http.StatusInternalServerError {
		t.Error("expected 500 for random error")
	}
	if readBodyStatusCode(&http.MaxBytesError{Limit: 100}) != http.StatusRequestEntityTooLarge {
		t.Error("expected 413 for MaxBytesError")
	}
}
