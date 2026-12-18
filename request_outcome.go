package vivid

import (
	"context"
	"errors"
)

// RequestOutcome 表示本次调用是否已被框架明确拒绝，不推断业务事务的提交结果。
type RequestOutcome uint8

const (
	// RequestOutcomeUnknown 表示可能已经处理，应先核对业务结果。
	RequestOutcomeUnknown RequestOutcome = iota
	// RequestOutcomeSucceeded 表示调用没有返回错误；具体完成边界由所调用的 API 决定。
	RequestOutcomeSucceeded
	// RequestOutcomeRejected 表示框架明确拒绝了本次请求，未将其交给业务处理。
	RequestOutcomeRejected
)

// RequestOutcomeOf 将框架请求错误归并为完成、明确拒绝和结果未知。
// 超时、取消、断线、生命周期结束及无法识别的业务错误均保守视为未知。
// 只有本次调用的框架错误可用于判定；业务自行返回同名错误不构成未执行证明。
func RequestOutcomeOf(err error) RequestOutcome {
	if err == nil {
		return RequestOutcomeSucceeded
	}
	// 明确未知必须覆盖其中包装的容量或拒绝原因。
	for _, unknown := range []error{
		ErrorRequestOutcomeUnknown, ErrorVirtualOutcomeUnknown, ErrorClusterStoreOutcomeUnknown,
		ErrorCoordinationOutcomeUnknown, ErrorDeliveryOutcomeUnknown, ErrorTopicOutcomeUnknown,
	} {
		if errors.Is(err, unknown) {
			return RequestOutcomeUnknown
		}
	}
	// 合并的独立错误必须全部明确拒绝，任一未知分支都不能被拒绝原因遮盖。
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return RequestOutcomeUnknown
		}
		for _, cause := range causes {
			if cause == nil || RequestOutcomeOf(cause) != RequestOutcomeRejected {
				return RequestOutcomeUnknown
			}
		}
		return RequestOutcomeRejected
	}
	if framework, ok := err.(*Error); ok && framework.code == ErrorRequestRejected.code {
		return RequestOutcomeRejected
	}
	if _, framework := err.(*Error); !framework {
		if wrapped, ok := err.(interface{ Unwrap() error }); ok {
			if cause := wrapped.Unwrap(); cause != nil {
				return RequestOutcomeOf(cause)
			}
		}
	}
	for _, uncertain := range []error{
		context.Canceled, context.DeadlineExceeded, ErrorFutureTimeout,
		ErrorRemotingEndpointSendData, ErrorRemotingStopped,
		ErrorActorDeaded, ErrorActorSystemStopped, ErrorFutureMessageTypeMismatch,
	} {
		if errors.Is(err, uncertain) {
			return RequestOutcomeUnknown
		}
	}
	if framework, ok := err.(*Error); ok {
		for _, rejected := range []*Error{
			ErrorRemotingReceiveOverloaded, ErrorMailboxOverloaded, ErrorVirtualCallStreamClosed,
			ErrorRemotingDialQueueFull, ErrorRemotingPendingEnvelopsFull, ErrorRemotingTotalPendingEnvelopsFull,
			ErrorVirtualRouteOverloaded, ErrorVirtualPendingMessagesFull, ErrorVirtualActivationLimitReached,
			ErrorMailboxAdmissionUnsupported, ErrorFutureInvalid,
		} {
			if framework.code == rejected.code {
				return RequestOutcomeRejected
			}
		}
		// 无法识别的外层框架错误不从内部原因推导未执行业务。
		return RequestOutcomeUnknown
	}
	return RequestOutcomeUnknown
}

// IsOverloaded 判断框架是否报告容量不足；不表示可以安全重试。
// 应同时检查 RequestOutcomeOf，未知结果仍需先核对业务结果。
func IsOverloaded(err error) bool {
	for _, overloaded := range []error{
		ErrorRemotingReceiveOverloaded, ErrorMailboxOverloaded, ErrorRemotingDialQueueFull,
		ErrorRemotingPendingEnvelopsFull, ErrorRemotingTotalPendingEnvelopsFull,
		ErrorVirtualRouteOverloaded, ErrorVirtualPendingMessagesFull, ErrorVirtualActivationLimitReached,
		ErrorClusterStoreOverloaded, ErrorCoordinationOverloaded, ErrorAsyncOverloaded,
		ErrorDeliveryOverloaded, ErrorTopicOverloaded,
	} {
		if errors.Is(err, overloaded) {
			return true
		}
	}
	return false
}
