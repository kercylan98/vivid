package vivid_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/stretchr/testify/require"
)

func TestRequestOutcome_AdmissionAndUncertainty(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want vivid.RequestOutcome
	}{
		{"completed", nil, vivid.RequestOutcomeSucceeded},
		{"mailbox full", vivid.ErrorMailboxOverloaded, vivid.RequestOutcomeRejected},
		{"receive full", vivid.ErrorRemotingReceiveOverloaded, vivid.RequestOutcomeRejected},
		{"routing full", vivid.ErrorVirtualRouteOverloaded, vivid.RequestOutcomeRejected},
		{"unsent dial timeout", vivid.ErrorRequestRejected.With(context.DeadlineExceeded), vivid.RequestOutcomeRejected},
		{"wrapped unsent timeout", fmt.Errorf("route: %w", vivid.ErrorRequestRejected.With(context.DeadlineExceeded)), vivid.RequestOutcomeRejected},
		{"wrapped rejection", fmt.Errorf("send: %w", vivid.ErrorRemotingPendingEnvelopsFull), vivid.RequestOutcomeRejected},
		{"timeout", vivid.ErrorFutureTimeout, vivid.RequestOutcomeUnknown},
		{"canceled", context.Canceled, vivid.RequestOutcomeUnknown},
		{"deadline", context.DeadlineExceeded, vivid.RequestOutcomeUnknown},
		{"closed", io.ErrClosedPipe, vivid.RequestOutcomeUnknown},
		{"send error", vivid.ErrorRemotingEndpointSendData, vivid.RequestOutcomeUnknown},
		{"owner stopped", vivid.ErrorActorSystemStopped, vivid.RequestOutcomeUnknown},
		{"owner dead", vivid.ErrorActorDeaded, vivid.RequestOutcomeUnknown},
		{"business failure", errors.New("operation failed"), vivid.RequestOutcomeUnknown},
		{"wrong reply", vivid.ErrorFutureMessageTypeMismatch, vivid.RequestOutcomeUnknown},
		{"unknown wraps full", vivid.ErrorRequestOutcomeUnknown.With(vivid.ErrorMailboxOverloaded), vivid.RequestOutcomeUnknown},
		{"store unknown wraps full", vivid.ErrorClusterStoreOutcomeUnknown.With(vivid.ErrorMailboxOverloaded), vivid.RequestOutcomeUnknown},
		{"joined canceled full", errors.Join(context.Canceled, vivid.ErrorMailboxOverloaded), vivid.RequestOutcomeUnknown},
		{"joined unknown rejection", errors.Join(vivid.ErrorRequestRejected, vivid.ErrorVirtualOutcomeUnknown), vivid.RequestOutcomeUnknown},
		{"joined business rejection", errors.Join(vivid.ErrorRequestRejected, errors.New("business failed")), vivid.RequestOutcomeUnknown},
		{"joined rejected", errors.Join(vivid.ErrorRequestRejected, vivid.ErrorMailboxOverloaded), vivid.RequestOutcomeRejected},
		{"unknown outer error", vivid.ErrorException.With(vivid.ErrorMailboxOverloaded), vivid.RequestOutcomeUnknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, vivid.RequestOutcomeOf(test.err))
		})
	}
}

func TestRequestOutcome_WireCodesPreserveDecision(t *testing.T) {
	for _, original := range []*vivid.Error{
		vivid.ErrorRequestRejected.With(context.DeadlineExceeded),
		vivid.ErrorRemotingReceiveOverloaded,
		vivid.ErrorVirtualCallStreamClosed,
		vivid.ErrorRequestOutcomeUnknown.With(vivid.ErrorMailboxOverloaded),
		vivid.ErrorVirtualOutcomeUnknown.With(context.Canceled),
	} {
		writer := serialization.GetWriter()
		require.NoError(t, original.Encode(writer, original))
		data := writer.Bytes()
		serialization.PutWriter(writer)
		reader := serialization.GetReader(data)
		decoded := new(vivid.Error)
		err := decoded.Decode(reader, decoded)
		serialization.PutReader(reader)
		require.NoError(t, err)
		require.Equal(t, vivid.RequestOutcomeOf(original), vivid.RequestOutcomeOf(decoded))
		if original == vivid.ErrorRemotingReceiveOverloaded {
			require.True(t, vivid.IsOverloaded(decoded))
		}
	}
}

func TestIsOverloaded_DoesNotImplySafeRetry(t *testing.T) {
	err := vivid.ErrorRequestOutcomeUnknown.With(vivid.ErrorMailboxOverloaded)
	require.True(t, vivid.IsOverloaded(err))
	require.Equal(t, vivid.RequestOutcomeUnknown, vivid.RequestOutcomeOf(err))
	require.False(t, vivid.IsOverloaded(nil))
	require.False(t, vivid.IsOverloaded(context.Canceled))
}
