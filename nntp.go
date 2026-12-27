package main

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Tensai75/nntpPool"
)

var pool nntpPool.ConnectionPool

var tooManyConnsOnce sync.Once

func initNntpPool() error {
	var err error

	// the pool reports through these channels (also while New connects)
	go func() {
		for {
			select {
			case v := <-nntpPool.LogChan:
				Log.Debug("NNTPPool%v", v)
			case w := <-nntpPool.WarnChan:
				warning := w.Error()
				if strings.Contains(warning, "502") || strings.Contains(warning, "482") {
					Log.Debug("NNTPPool%v", warning)
					tooManyConnsOnce.Do(func() {
						fmt.Println()
						Log.Warn("The server reports too many connections - another download or search may be using this account. Waiting and retrying every 10 s; the search continues with the connections available.")
					})
				} else {
					Log.Warn("NNTPPool%v", warning)
				}
			}
		}
	}()

	pool, err = nntpPool.New(&nntpPool.Config{
		Name:                  "",
		Host:                  conf.Directsearch.Host,
		Port:                  uint32(conf.Directsearch.Port),
		SSL:                   conf.Directsearch.SSL,
		SkipSSLCheck:          conf.Directsearch.SkipCheck,
		User:                  conf.Directsearch.Username,
		Pass:                  conf.Directsearch.Password,
		ConnWaitTime:          time.Duration(10) * time.Second,
		MaxConns:              uint32(conf.Directsearch.Connections),
		Compression:           conf.Directsearch.Compression,
		IdleTimeout:           30 * time.Second,
		HealthCheck:           true,
		MaxConnErrors:         3,
		MaxTooManyConnsErrors: 1, // a refusal lowers the limit to the connections open
	}, 0)
	if err != nil {
		return err
	}

	// the metrics need the pool: start them only once New has succeeded (a failed New
	// left a nil pool, and pool.Conns() panicked)
	go func() {
		for {
			time.Sleep(5 * time.Second)
			used, total := pool.Conns()
			Log.Debug("NNTPPool: %d of %d connections in use", used, total)
		}
	}()

	return nil
}
