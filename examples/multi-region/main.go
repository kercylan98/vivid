// 三个进程分别提供 HTTP 入口、虚拟 Actor 托管与一个协调投票副本。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
)

var regions = [3]string{"east", "west", "north"}

type profile struct {
	DisplayName string `json:"display_name"`
	Version     uint64 `json:"version"`
	OperationID string `json:"operation_id"`
}

type profileRequest struct {
	Update          bool   `json:"-"`
	DisplayName     string `json:"display_name"`
	ExpectedVersion uint64 `json:"expected_version"`
	OperationID     string `json:"operation_id"`
}

func (*profileRequest) Encode(w *vivid.Writer, message any) error {
	m := message.(*profileRequest)
	return w.Write(m.Update, m.DisplayName, m.ExpectedVersion, m.OperationID).Err()
}

func (*profileRequest) Decode(r *vivid.Reader, message any) error {
	m := message.(*profileRequest)
	return r.Read(&m.Update, &m.DisplayName, &m.ExpectedVersion, &m.OperationID)
}

type profileResponse struct {
	Profile  profile `json:"profile"`
	Region   string  `json:"region"`
	Conflict bool    `json:"conflict,omitempty"`
	Error    string  `json:"error,omitempty"`
}

func (*profileResponse) Encode(w *vivid.Writer, message any) error {
	m := message.(*profileResponse)
	return w.Write(m.Profile.DisplayName, m.Profile.Version, m.Profile.OperationID, m.Region, m.Conflict, m.Error).Err()
}

func (*profileResponse) Decode(r *vivid.Reader, message any) error {
	m := message.(*profileResponse)
	return r.Read(&m.Profile.DisplayName, &m.Profile.Version, &m.Profile.OperationID, &m.Region, &m.Conflict, &m.Error)
}

type profileActor struct {
	state  profile
	save   vivid.VirtualStateSaver
	region string
}

func (a *profileActor) OnRestoreVirtualState(data []byte, save vivid.VirtualStateSaver) error {
	a.save = save
	if len(data) != 0 {
		return json.Unmarshal(data, &a.state)
	}
	return nil
}

func (a *profileActor) OnReceive(ctx vivid.ActorContext) {
	m, ok := ctx.Message().(*profileRequest)
	if !ok {
		return
	}
	response := &profileResponse{Profile: a.state, Region: a.region}
	if m.Update {
		if m.ExpectedVersion != a.state.Version {
			response.Conflict = true
		} else if a.state.Version == ^uint64(0) {
			response.Error = "profile version exhausted"
		} else {
			next := profile{DisplayName: m.DisplayName, Version: a.state.Version + 1, OperationID: m.OperationID}
			data, err := json.Marshal(next)
			if err == nil {
				err = a.save(data)
			}
			if err != nil {
				response.Error = err.Error()
			} else {
				a.state, response.Profile = next, next
			}
		}
	}
	ctx.Reply(response)
}

// homeRegion 只由稳定业务身份决定；访问入口和当前所在机房不参与计算。
func homeRegion(kind, name string) string {
	if kind != "profile" {
		return ""
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return regions[h.Sum32()%uint32(len(regions))]
}

var profiles = vivid.NewVirtualActorKind[string]("profile")

func newSystem(node int, addresses [3]string, path string, create bool) vivid.ActorSystem {
	members := make(map[uint64]string, len(addresses))
	for i, address := range addresses {
		members[uint64(i+1)] = address
	}
	return bootstrap.NewActorSystem(
		vivid.WithActorSystemRemoting(addresses[node-1]),
		vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(registry vivid.MessageRegistry) {
			registry.RegisterMessage("profile-request", new(profileRequest))
			registry.RegisterMessage("profile-response", new(profileResponse))
		})),
		vivid.WithActorSystemVirtualActor(profiles, func(name string) (*profileActor, error) {
			return &profileActor{region: regions[node-1]}, nil
		}),
		vivid.WithActorSystemClusterOptions(
			vivid.WithActorSystemClusterName("multi-region-example"),
			vivid.WithActorSystemClusterDataCenter(regions[node-1]),
			vivid.WithActorSystemClusterBootstrap(true),
			vivid.WithActorSystemClusterSeeds(addresses[:]...),
			vivid.WithActorSystemClusterCoordinationMembers(members),
			vivid.WithActorSystemClusterCoordination(vivid.ClusterCoordinationOptions{
				NodeID: uint64(node), Path: path, Create: create,
				HeartbeatInterval: 200 * time.Millisecond, ElectionMin: 1500 * time.Millisecond, ElectionMax: 2500 * time.Millisecond,
			}),
			vivid.WithActorSystemClusterVirtualActorRouting(vivid.VirtualActorRoutingOptions{
				PreferredDataCenter: homeRegion, Timeout: 10 * time.Second,
				HeartbeatInterval: time.Second, FailureTimeout: 10 * time.Second,
			}),
		),
	)
}

func handler(system vivid.ActorSystem) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/profiles/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPut {
			w.Header().Set("Allow", "GET, PUT")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		id := r.PathValue("id")
		if len(id) == 0 || len(id) > 128 {
			http.Error(w, "invalid profile id", http.StatusBadRequest)
			return
		}
		request := new(profileRequest)
		if r.Method == http.MethodPut {
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			decoder.DisallowUnknownFields()
			err := decoder.Decode(request)
			if err == nil {
				var extra any
				if decoder.Decode(&extra) != io.EOF {
					err = errors.New("one JSON value is required")
				}
			}
			if err != nil || request.OperationID == "" || len(request.OperationID) > 128 || len(request.DisplayName) > 1024 {
				http.Error(w, "invalid profile update", http.StatusBadRequest)
				return
			}
			request.Update = true
		}
		ref, err := profiles.Ref(id)
		if err != nil {
			http.Error(w, "invalid profile identity", http.StatusBadRequest)
			return
		}
		future := system.Ask(ref, request, 15*time.Second)
		stop := context.AfterFunc(r.Context(), func() { future.Close(r.Context().Err()) })
		defer stop()
		value, err := future.Result()
		response, ok := value.(*profileResponse)
		if err != nil || !ok || response == nil {
			// 写入只发送一次；超时后由调用方读取核对，不能自动重试 PUT。
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "cluster request failed; write outcome may be unknown", "operation_id": request.OperationID})
			return
		}
		status := http.StatusOK
		if response.Error != "" {
			status = http.StatusServiceUnavailable
		} else if response.Conflict {
			status = http.StatusConflict
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(response)
	})
	return mux
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() (err error) {
	node := flag.Int("node", 1, "地域节点编号：1 east、2 west、3 north")
	members := flag.String("members", "127.0.0.1:9101,127.0.0.1:9102,127.0.0.1:9103", "按节点编号排列的三个 Remoting 地址")
	httpAddress := flag.String("http", "127.0.0.1:8101", "本节点 HTTP 监听地址")
	path := flag.String("path", "node-1.wal", "本节点独立 WAL 路径")
	create := flag.Bool("create", false, "首次创建；已有 WAL 重启时省略")
	flag.Parse()
	parts := strings.Split(*members, ",")
	if *node < 1 || *node > 3 || len(parts) != 3 {
		return errors.New("node 必须为 1–3，members 必须包含三个地址")
	}
	addresses := [3]string{parts[0], parts[1], parts[2]}
	system := newSystem(*node, addresses, *path, *create)
	if err = system.Start(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, system.Stop(20*time.Second)) }()
	server := &http.Server{Addr: *httpAddress, Handler: handler(system), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	fmt.Printf("region=%s http=%s; 三个节点启动后可从任意入口访问 /profiles/{id}\n", regions[*node-1], *httpAddress)
	select {
	case err = <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if err = server.Shutdown(shutdown); err != nil {
			err = errors.Join(err, server.Close())
		}
		return err
	}
}
