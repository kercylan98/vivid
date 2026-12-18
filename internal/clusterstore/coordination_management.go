package clusterstore

import (
	"fmt"
	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/utils"
	"time"
)

// CoordinationLearnerRequest 请求 Leader 登记目标地址并预留不可替换的 Learner 身份。
// Timeout 默认 5 秒且包含排队时间；超时后先查询，再用相同编号、地址和地域继续。
type CoordinationLearnerRequest struct {
	ID         uint64
	Address    string
	DataCenter string
	Timeout    time.Duration
}

// CoordinationLearnerAdmission 等待目标在本任确认指定预留，再提交正式Learner接纳。
// Timeout 默认5秒，包含排队、确认和提交；不授予投票权，不自动转发或重试。
type CoordinationLearnerAdmission struct {
	ID, ReservationRevision, ExpectedVersion uint64
	Timeout                                  time.Duration
}

func (r CoordinationLearnerAdmission) Validate() error {
	if r.ID == 0 || r.ReservationRevision == 0 || r.ExpectedVersion == 0 || r.Timeout < 0 {
		return vivid.ErrorIllegalArgument.WithMessage("learner admission requires an ID, reservation revision, configuration version and nonnegative timeout")
	}
	return nil
}

func (r CoordinationLearnerRequest) Validate() error {
	if r.ID == 0 || r.Timeout < 0 || !validMemberDataCenter(r.DataCenter) {
		return vivid.ErrorIllegalArgument.WithMessage("learner preparation requires a nonzero ID, valid data center and nonnegative timeout")
	}
	if _, ok := utils.NormalizeRemoteAddress(r.Address); !ok {
		return vivid.ErrorIllegalArgument.WithMessage("learner preparation requires a remote address")
	}
	return nil
}

// CoordinationLearnerPhase 表示本地已应用的成员准备阶段。
type CoordinationLearnerPhase uint8

const (
	CoordinationLearnerUnregistered CoordinationLearnerPhase = iota
	CoordinationLearnerRegistered
	CoordinationLearnerReserved
	CoordinationLearnerAdmitted
	CoordinationLearnerRemoved
)

// CoordinationLearnerPreparation 是准备请求的本地结果；仅 Reserved 提供首次启动凭据。
// 它不表示目标已在线、追平或取得投票权。
type CoordinationLearnerPreparation struct {
	ID, Applied, RegistrationRevision, ReservationRevision uint64
	Address                                                string
	DataCenter                                             string
	Phase                                                  CoordinationLearnerPhase
	Bootstrap                                              *vivid.CoordinationBootstrap
}

// CoordinationLearnerError 保留结果未知时最后尝试的日志位置；不表示该阶段已经提交。
type CoordinationLearnerError struct {
	ID, Index, Term uint64
	Err             error
}

func (e *CoordinationLearnerError) Error() string {
	return fmt.Sprintf("coordination learner %d at %d/%d: %v", e.ID, e.Index, e.Term, e.Err)
}

func (e *CoordinationLearnerError) Unwrap() error { return e.Err }
