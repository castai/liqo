// Copyright 2019-2026 The Liqo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package connection

import (
	"context"
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/liqotech/liqo/pkg/conncheck"
)

func TestNewConnCheckerWithRetryRetriesAddressUnavailable(t *testing.T) {
	expected := &conncheck.ConnChecker{}
	attempts := 0
	newChecker := func(*conncheck.Options) (*conncheck.ConnChecker, error) {
		attempts++
		if attempts < 3 {
			return nil, fmt.Errorf("failed to listen: %w", syscall.EADDRNOTAVAIL)
		}
		return expected, nil
	}

	checker, err := newConnCheckerWithRetry(t.Context(), &conncheck.Options{}, newChecker, time.Millisecond)

	require.NoError(t, err)
	require.Same(t, expected, checker)
	require.Equal(t, 3, attempts)
}

func TestNewConnCheckerWithRetryDoesNotRetryPermanentErrors(t *testing.T) {
	attempts := 0
	newChecker := func(*conncheck.Options) (*conncheck.ConnChecker, error) {
		attempts++
		return nil, fmt.Errorf("failed to listen: %w", syscall.EADDRINUSE)
	}

	checker, err := newConnCheckerWithRetry(t.Context(), &conncheck.Options{}, newChecker, time.Millisecond)

	require.ErrorIs(t, err, syscall.EADDRINUSE)
	require.Nil(t, checker)
	require.Equal(t, 1, attempts)
}

func TestNewConnCheckerWithRetryStopsOnContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	attempts := 0
	newChecker := func(*conncheck.Options) (*conncheck.ConnChecker, error) {
		attempts++
		cancel()
		return nil, fmt.Errorf("failed to listen: %w", syscall.EADDRNOTAVAIL)
	}

	checker, err := newConnCheckerWithRetry(ctx, &conncheck.Options{}, newChecker, time.Hour)

	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, checker)
	require.Equal(t, 1, attempts)
}

func TestNewConnCheckerWithRetryStopsOnContextDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	newChecker := func(*conncheck.Options) (*conncheck.ConnChecker, error) {
		return nil, fmt.Errorf("failed to listen: %w", syscall.EADDRNOTAVAIL)
	}

	checker, err := newConnCheckerWithRetry(ctx, &conncheck.Options{}, newChecker, time.Millisecond)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, checker)
}
