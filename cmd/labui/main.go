package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/labui"
)

func main() {
	port := flag.Int("port", 18090, "local lab UI port")
	flag.Parse()
	if err := run(*port); err != nil {
		log.Fatal(err)
	}
}

func run(port int) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	listener, err := labui.Listen(port)
	if err != nil {
		return err
	}
	defer listener.Close()
	helper, err := labui.New(".", listener.Addr().(*net.TCPAddr).Port)
	if err != nil {
		return err
	}
	sampling := make(chan struct{})
	go func() {
		defer close(sampling)
		helper.Run(ctx)
	}()

	server := &http.Server{Handler: helper, ReadTimeout: 20 * time.Second}
	result := make(chan error, 1)
	go func() { result <- server.Serve(listener) }()
	log.Printf("CloudAdapt lab UI at http://%s", listener.Addr())
	select {
	case <-ctx.Done():
	case err = <-result:
		stop()
	}
	helper.Close()
	<-sampling
	shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if shutdownErr := server.Shutdown(shutdown); err == nil {
		err = shutdownErr
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
