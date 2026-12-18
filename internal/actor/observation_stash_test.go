package actor

import (
	"fmt"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/stretchr/testify/require"
)

func TestObservationRepeatedStashHasBoundedEnvelopeDepth(t *testing.T) {
	for _, capacity := range []int{0, 1} {
		t.Run(fmt.Sprint(capacity), func(t *testing.T) {
			system, _ := operationObservedSystem(t)
			done, stashed := make(chan int, 1), make(chan struct{}, 1)
			iterations, maxDepth := 0, 0
			ref, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
				if _, ok := ctx.Message().(stashUnwrap); ok {
					ctx.Unstash()
					return
				}
				if _, ok := ctx.Message().(int); !ok {
					return
				}
				iterations++
				e, depth := ctx.(*Context).envelop, 0
				for e != nil {
					depth++
					if depth > 16 {
						break
					}
					wrapped, ok := e.(interface{ UnwrapEnvelop() vivid.Envelop })
					if !ok {
						break
					}
					e = wrapped.UnwrapEnvelop()
				}
				maxDepth = max(maxDepth, depth)
				if iterations == 100 {
					done <- maxDepth
					return
				}
				ctx.Stash()
				stashed <- struct{}{}
			}), vivid.WithActorMailboxCapacity(capacity))
			require.NoError(t, err)
			value, _ := system.actorContexts.Load(ref.GetPath())
			ctx := value.(*Context)
			system.Tell(ref, 1)
			deadline := time.After(3 * time.Second)
			for {
				select {
				case <-stashed:
					ctx.mailbox.Enqueue(mailbox.NewEnvelop(true, system.Ref(), ref, stashUnwrap{}))
				case depth := <-done:
					require.LessOrEqual(t, depth, 4)
					return
				case <-deadline:
					t.Fatal("stashed message did not resume")
				}
			}
		})
	}
}

type stashUnwrap struct{}
