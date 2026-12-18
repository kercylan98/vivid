package remoting

import (
	"fmt"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/observability"
)

type NetworkEnvelopHandler interface {
	HandleRemotingEnvelop(system bool, sender, receiver string, messageInstance any) error
	HandleFailedRemotingEnvelop(envelop vivid.Envelop)
}

type FailedEnvelopHandler interface {
	HandleFailedRemotingEnvelop(envelop vivid.Envelop)
}

type ActorSystemEnvelopTarget interface {
	Tell(recipient vivid.ActorRef, message vivid.Message)
	HeartbeatProbe(ref vivid.ActorRef) *vivid.Heartbeat
	ParseRef(actorRef string) (vivid.ActorRef, error)
	ResolveMailbox(receiver vivid.ActorRef) vivid.Mailbox
	Logger() log.Logger
}

func NewActorSystemEnvelopHandler(target ActorSystemEnvelopTarget, failedHandler FailedEnvelopHandler, options ...vivid.ActorSystemRemotingOptions) NetworkEnvelopHandler {
	opts := vivid.NewActorSystemRemotingOptions()
	if len(options) > 0 {
		provided := options[0]
		opts.Observation = provided.Observation
		if provided.ReceiveCapacity > 0 {
			opts.ReceiveCapacity = provided.ReceiveCapacity
		}
		if provided.ReceiveMaxBytes > 0 {
			opts.ReceiveMaxBytes = provided.ReceiveMaxBytes
		}
		if provided.ReceiveActorCapacity > 0 {
			opts.ReceiveActorCapacity = provided.ReceiveActorCapacity
		}
		if provided.ReceiveActorMaxBytes > 0 {
			opts.ReceiveActorMaxBytes = provided.ReceiveActorMaxBytes
		}
	}
	return &actorSystemEnvelopHandler{
		target:        target,
		failedHandler: failedHandler,
		receiving:     mailbox.NewReceiveBudget(opts.ReceiveCapacity, opts.ReceiveMaxBytes, opts.ReceiveActorCapacity, opts.ReceiveActorMaxBytes, opts.Observation),
		observation:   opts.Observation,
	}
}

type actorSystemEnvelopHandler struct {
	target        ActorSystemEnvelopTarget
	failedHandler FailedEnvelopHandler
	receiving     *mailbox.ReceiveBudget
	observation   *observability.Observer
}

func (h *actorSystemEnvelopHandler) HandleRemotingEnvelop(system bool, sender, receiver string, messageInstance any) error {
	return h.HandleSizedRemotingEnvelop(system, sender, receiver, messageInstance, 0)
}

// HandleSizedRemotingEnvelop 的字节数来自已校验的线上信封，解码预算仍独立执行。
func (h *actorSystemEnvelopHandler) HandleSizedRemotingEnvelop(system bool, sender, receiver string, messageInstance any, size int) error {
	return h.handleRemotingEnvelop(system, sender, receiver, messageInstance, size, observationMetadata{})
}

// HandleObservedRemotingEnvelop 在接收额度包装内保留业务链路身份。
func (h *actorSystemEnvelopHandler) HandleObservedRemotingEnvelop(system bool, sender, receiver string, messageInstance any, size int, context observability.TraceContext, messageID, requestID string) error {
	metadata := observationMetadata{context, messageID, requestID}
	if !metadata.valid() {
		return errObservationMetadata
	}
	return h.handleRemotingEnvelop(system, sender, receiver, messageInstance, size, metadata)
}

func (h *actorSystemEnvelopHandler) handleRemotingEnvelop(system bool, sender, receiver string, messageInstance any, size int, metadata observationMetadata) error {
	if h.target == nil {
		return vivid.ErrorIllegalArgument.WithMessage("actor system envelop target is nil")
	}

	var (
		senderRef   vivid.ActorRef
		receiverRef vivid.ActorRef
		err         error
	)
	if sender != "" {
		senderRef, err = h.target.ParseRef(sender)
		if err != nil {
			h.target.Logger().Warn("invalid sender ref", log.String("ref", sender), log.Any("err", err))
			return fmt.Errorf("%w: invalid sender ref, %s", err, sender)
		}
	}
	receiverRef, err = h.target.ParseRef(receiver)
	if err != nil {
		h.target.Logger().Warn("invalid receiver ref", log.String("ref", receiver), log.Any("err", err))
		return fmt.Errorf("%w: invalid receiver ref, %s", err, receiver)
	}

	if heartbeat, ok := messageInstance.(*vivid.Heartbeat); ok && heartbeat.Ref == nil {
		h.target.Tell(senderRef, h.HeartbeatProbe(receiverRef))
		return nil
	}

	receiverMailbox := h.target.ResolveMailbox(receiverRef)
	var envelope vivid.Envelop = mailbox.NewEnvelop(system, senderRef, receiverRef, messageInstance)
	if !metadata.empty() {
		envelope = &observedEnvelop{Envelop: envelope, metadata: metadata}
	}
	if !controlEnvelop(envelope) {
		if receiving, ok := receiverMailbox.(interface {
			ReserveReceive(vivid.Envelop, int, *mailbox.ReceiveBudget) (vivid.Envelop, error)
		}); ok {
			original := envelope
			envelope, err = receiving.ReserveReceive(envelope, size, h.receiving)
			if err != nil {
				recordRemoting(h.observation, metadata, sender, observability.PhaseAdmission, observability.OutcomeRejected, observability.ReasonCapacity, time.Time{})
				if rejected, ok := h.target.(interface{ RejectRemoteEnvelop(vivid.Envelop, error) }); ok {
					rejected.RejectRemoteEnvelop(original, err)
				} else if h.failedHandler != nil {
					h.failedHandler.HandleFailedRemotingEnvelop(original)
				}
				return nil
			}
			recordRemoting(h.observation, metadata, sender, observability.PhaseAdmission, observability.OutcomeOK, observability.ReasonNone, time.Time{})
		}
	}
	receiverMailbox.Enqueue(envelope)
	return nil
}

func (h *actorSystemEnvelopHandler) HandleFailedRemotingEnvelop(envelop vivid.Envelop) {
	if h.failedHandler != nil {
		h.failedHandler.HandleFailedRemotingEnvelop(envelop)
	}
}

func (h *actorSystemEnvelopHandler) HeartbeatProbe(ref vivid.ActorRef) *vivid.Heartbeat {
	return h.target.HeartbeatProbe(ref)
}
