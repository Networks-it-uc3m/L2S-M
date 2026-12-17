package controller

import (
	l2smv1 "github.com/Networks-it-uc3m/L2S-M/api/v1"
	"strings"
)

// Keep the wire representation as [] rather than null. Blank entries do not
// name an algorithm and are treated the same as an empty list.
func ccipsAlgorithms(values []string) []string {
	algorithms := make([]string, 0, len(values))
	for _, value := range values {
		if algorithm := strings.TrimSpace(value); algorithm != "" {
			algorithms = append(algorithms, algorithm)
		}
	}
	return algorithms
}

// Also default in the controller for resources read before CRD defaulting was
// installed. Explicit values, including zero, remain untouched.
func ccipsLifetime(value *l2smv1.CcipsLifetime, fallback int) *l2smv1.CcipsLifetime {
	if value == nil {
		return &l2smv1.CcipsLifetime{NTime: fallback}
	}
	return value
}
