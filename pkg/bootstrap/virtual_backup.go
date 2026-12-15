package bootstrap

import (
	"slices"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/internal/utils"
)

// ExportVirtualActorBackup 从已停止的协调副本导出业务快照到新文件，不覆盖目标。
// 仅包含该副本持久化的已提交业务状态，可能落后于原组；不导出归属、会话或共识身份。
// source 使用原始集群声明及本副本 Path/NodeID；Create 被忽略，源 WAL 必须存在且未被占用。
func ExportVirtualActorBackup(path string, source *vivid.ActorSystemClusterOptions) error {
	config, err := virtualBackupConfig(source, false)
	if err != nil {
		return err
	}
	return clusterstore.ExportVirtualBackup(path, source.Coordination.Path, config)
}

// RestoreVirtualActorBackup 将同一备份分别恢复到新集群各初始节点的全新 WAL。
// target 必须使用不同的集群名称及一致的初始成员声明，不接受 Bootstrap 或已有 WAL。
// 成功后以相同 target 和 Create:false 启动；恢复不修改传入选项。
// 出错时最终 WAL 仍可能已发布，应保留目录并检查恢复结果，不能自动清空或重新创建。
func RestoreVirtualActorBackup(path string, target *vivid.ActorSystemClusterOptions) error {
	config, err := virtualBackupConfig(target, true)
	if err != nil {
		return err
	}
	return clusterstore.RestoreVirtualBackup(path, target.Coordination.Path, config)
}

func virtualBackupConfig(options *vivid.ActorSystemClusterOptions, restore bool) (clusterstore.RaftConfig, error) {
	if options == nil || options.Coordination == nil || restore && options.Coordination.Bootstrap != nil {
		return clusterstore.RaftConfig{}, vivid.ErrorIllegalArgument.WithMessage("backup requires coordination options; restore requires an initial member")
	}
	if err := options.Validate(); err != nil {
		return clusterstore.RaftConfig{}, err
	}
	config := clusterstore.RaftConfig{GroupID: options.Name, NodeID: options.Coordination.NodeID, Learners: slices.Clone(options.CoordinationLearners)}
	if bootstrap := options.Coordination.Bootstrap; bootstrap != nil {
		config.Bootstrap = &clusterstore.RaftBootstrap{Address: bootstrap.Address, Revision: bootstrap.Revision, Digest: bootstrap.Digest}
	}
	for id, address := range options.CoordinationMembers {
		address, _ = utils.NormalizeRemoteAddress(address)
		config.Registration = append(config.Registration, clusterstore.RegisteredMember{ID: id, Address: address})
		if !slices.Contains(config.Learners, id) {
			config.Voters = append(config.Voters, id)
		}
	}
	return config, nil
}
