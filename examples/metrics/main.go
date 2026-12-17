// 启动本地 Actor 负载并将现有指标提供给 Prometheus 抓取。
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/bootstrap"
	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/kercylan98/vivid/pkg/metrics/prometheus"
)

func run(address string) (err error) {
	m := metrics.NewDefaultMetrics()
	handler, err := prometheus.NewHandler(m)
	if err != nil {
		return err
	}
	system := bootstrap.NewActorSystem(vivid.WithActorSystemEnableMetrics(true), vivid.WithActorSystemMetrics(m))
	if err = system.Start(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, system.Stop(5*time.Second)) }()
	_, err = system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch ctx.Message().(type) {
		case *vivid.OnLaunch:
			if _, err := ctx.Scheduler().Loop(ctx.Ref(), time.Second, "tick"); err != nil {
				ctx.Failed(err)
			}
		case string:
			ctx.Metrics().Counter("business_ticks_total").Inc()
		}
	}))
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", handler)
	server := &http.Server{Addr: address, Handler: mux, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	log.Printf("Prometheus metrics: %s/metrics", address)
	select {
	case err = <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err = server.Shutdown(shutdown); err != nil {
			err = errors.Join(err, server.Close())
		}
		return err
	}
}

func main() {
	address := flag.String("listen", "127.0.0.1:2112", "Prometheus 抓取监听地址")
	flag.Parse()
	if err := run(*address); err != nil {
		log.Fatal(err)
	}
}
