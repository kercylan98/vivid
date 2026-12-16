package actor

import (
	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/future"
)

// 精确协议参数仅用于内部边界测试，不进入系统公开接口或生产管理入口。
func (s *System) admitCoordinationLearner(admission clusterstore.CoordinationLearnerAdmission) vivid.Future[vivid.CoordinationConfigurationResult] {
	ref, err := s.coordinationTarget()
	if err == nil {
		err = admission.Validate()
	}
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationConfigurationResult](err)
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationConfigurationResult](s.Ask(ref, clusterstore.NewCoordinationLearnerAdmission(admission), 0))
}
