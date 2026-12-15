package actor

import (
	"slices"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/chain"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/future"
	"github.com/kercylan98/vivid/internal/guard"
	"github.com/kercylan98/vivid/internal/utils"
)

func (s *System) validateCoordination() error {
	o := s.options.ClusterOptions.Coordination
	if err := o.Validate(); err != nil {
		return err
	}
	if s.options.RemotingBindAddress == "" {
		return vivid.ErrorIllegalArgument.WithMessage("coordination requires Remoting")
	}
	localAddress := s.options.ClusterOptions.CoordinationMembers[o.NodeID]
	if o.Bootstrap != nil {
		localAddress = o.Bootstrap.Address
	}
	local, _ := utils.NormalizeRemoteAddress(localAddress)
	if local != s.options.RemotingAdvertiseAddress {
		return vivid.ErrorIllegalArgument.WithMessage("coordination local member must match Remoting advertise address")
	}
	return nil
}

func (c *systemChains) initializeCoordination(s *System) chain.Chain {
	return chain.ChainFN(func() error {
		if s.options.ClusterOptions == nil || s.options.ClusterOptions.Coordination == nil {
			return nil
		}
		o := s.options.ClusterOptions.Coordination
		routes := make(map[uint64]vivid.ActorRef, len(s.options.ClusterOptions.CoordinationMembers))
		for id, address := range s.options.ClusterOptions.CoordinationMembers {
			ref, err := NewRef(address, "/"+coordinationActorName)
			if err != nil {
				return vivid.ErrorIllegalArgument.With(err)
			}
			routes[id] = ref
		}
		config := coordinationInitialConfig(s.options.ClusterOptions, o.NodeID)
		if bootstrap := o.Bootstrap; bootstrap != nil {
			config.Bootstrap = &clusterstore.RaftBootstrap{Address: bootstrap.Address, Revision: bootstrap.Revision, Digest: bootstrap.Digest}
			ref, err := NewRef(bootstrap.Address, "/"+coordinationActorName)
			if err != nil {
				return vivid.ErrorIllegalArgument.With(err)
			}
			routes[o.NodeID] = ref
		}
		driver, err := clusterstore.NewRaftActor(clusterstore.RaftActorOptions{
			Path: o.Path, Config: config,
			Create: o.Create, Routes: routes, HeartbeatInterval: o.HeartbeatInterval, ElectionMin: o.ElectionMin, ElectionMax: o.ElectionMax,
		})
		if err != nil {
			return vivid.ErrorIllegalArgument.With(err)
		}
		ref, err := s.ActorOf(driver, vivid.WithActorName(coordinationActorName))
		if err != nil {
			return err
		}
		s.statusLock.Lock()
		s.coordinationRef = ref
		s.statusLock.Unlock()
		s.tell(true, s.Ref(), &guard.RegisterStopPriority{ActorRef: ref, Priority: coordinationStopPriority})
		// 本地 OnLaunch 完成 WAL 创建或恢复后才回应；不等待网络选主，也不套用业务 Ask 默认超时。
		return s.Ask(ref, clusterstore.CoordinationStatusRequest{}, 0).Wait()
	})
}

func (s *System) CoordinationStatus(timeout ...time.Duration) vivid.Future[vivid.CoordinationStatus] {
	ref, err := s.coordinationTarget()
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationStatus](err)
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationStatus](s.Ask(ref, clusterstore.CoordinationStatusRequest{}, timeout...))
}

func (s *System) coordinationTarget() (vivid.ActorRef, error) {
	s.statusLock.Lock()
	if s.status == ready {
		s.statusLock.Unlock()
		return nil, vivid.ErrorActorSystemNotStarted
	}
	if s.status == stop {
		s.statusLock.Unlock()
		return nil, vivid.ErrorActorSystemStopped
	}
	ref, enabled := s.coordinationRef, s.options.ClusterOptions != nil && s.options.ClusterOptions.Coordination != nil
	s.statusLock.Unlock()
	if !enabled {
		return nil, vivid.ErrorCoordinationNotEnabled
	}
	if ref == nil {
		return nil, vivid.ErrorCoordinationUnavailable
	}
	return ref, nil
}

func (s *System) CoordinationConfiguration(timeout ...time.Duration) vivid.Future[vivid.CoordinationConfiguration] {
	ref, err := s.coordinationTarget()
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationConfiguration](err)
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationConfiguration](s.Ask(ref, clusterstore.CoordinationConfigurationRequest{}, timeout...))
}

func (s *System) ChangeCoordinationConfiguration(change vivid.CoordinationConfigurationChange) vivid.Future[vivid.CoordinationConfigurationResult] {
	ref, err := s.coordinationTarget()
	if err == nil {
		err = change.Validate()
	}
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationConfigurationResult](err)
	}
	request := clusterstore.NewCoordinationChangeRequest(change)
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationConfigurationResult](s.Ask(ref, request, 0))
}

func (s *System) PrepareCoordinationLearner(request vivid.CoordinationLearnerRequest) vivid.Future[vivid.CoordinationLearnerPreparation] {
	ref, err := s.coordinationTarget()
	if err == nil {
		err = request.Validate()
	}
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationLearnerPreparation](err)
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationLearnerPreparation](s.Ask(ref, clusterstore.NewCoordinationLearnerRequest(request), 0))
}

func (s *System) CoordinationLearner(id uint64, timeout ...time.Duration) vivid.Future[vivid.CoordinationLearnerPreparation] {
	ref, err := s.coordinationTarget()
	if err == nil && id == 0 {
		err = vivid.ErrorIllegalArgument
	}
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationLearnerPreparation](err)
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationLearnerPreparation](s.Ask(ref, clusterstore.NewCoordinationLearnerQuery(id), timeout...))
}

func (s *System) AdmitCoordinationLearner(admission vivid.CoordinationLearnerAdmission) vivid.Future[vivid.CoordinationConfigurationResult] {
	ref, err := s.coordinationTarget()
	if err == nil {
		err = admission.Validate()
	}
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationConfigurationResult](err)
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationConfigurationResult](s.Ask(ref, clusterstore.NewCoordinationLearnerAdmission(admission), 0))
}

// coordinationInitialConfig 为托管与虚拟客户端构造相同启动身份，不从发现视图推导投票权。
func coordinationInitialConfig(options *vivid.ActorSystemClusterOptions, id uint64) clusterstore.RaftConfig {
	config := clusterstore.RaftConfig{GroupID: options.Name, NodeID: id, Voters: make([]uint64, 0, len(options.CoordinationMembers)), Learners: slices.Clone(options.CoordinationLearners)}
	slices.Sort(config.Learners)
	for member := range options.CoordinationMembers {
		address, _ := utils.NormalizeRemoteAddress(options.CoordinationMembers[member])
		config.Registration = append(config.Registration, clusterstore.RegisteredMember{ID: member, Address: address})
		if _, learner := slices.BinarySearch(config.Learners, member); !learner {
			config.Voters = append(config.Voters, member)
		}
	}
	slices.Sort(config.Voters)
	return config
}

func (s *System) ReplaceCoordinationMember(request vivid.CoordinationMemberReplacement) vivid.Future[vivid.CoordinationMemberReplacementStatus] {
	ref, err := s.coordinationTarget()
	if err == nil {
		err = request.Validate()
	}
	if err != nil {
		return future.NewFutureFail[vivid.CoordinationMemberReplacementStatus](err)
	}
	return vivid.NewTypedFuture[vivid.Message, vivid.CoordinationMemberReplacementStatus](s.Ask(ref, clusterstore.CoordinationReplacementRequest{Request: request}, 0))
}
