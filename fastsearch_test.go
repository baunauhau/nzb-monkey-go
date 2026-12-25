package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
	"github.com/Tensai75/nntpPool"
)

// tinyNNTP: groups with n articles each, one article per second from tinyEpoch * rate;
// "big" has 4 times as many articles in the same time as "small".
var tinyEpoch = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

var tinyGroups = map[string]int{"alt.binaries.small": 100000, "alt.binaries.big": 400000}

func serveTiny(t *testing.T) net.Listener {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r, w := bufio.NewReader(c), bufio.NewWriter(c)
				group := ""
				fmt.Fprint(w, "200 tiny\r\n")
				w.Flush()
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					f := strings.Fields(line)
					switch strings.ToUpper(f[0]) {
					case "AUTHINFO":
						if strings.EqualFold(f[1], "USER") {
							fmt.Fprint(w, "381 more\r\n")
						} else {
							fmt.Fprint(w, "281 ok\r\n")
						}
					case "GROUP":
						group = f[1]
						n := tinyGroups[group]
						fmt.Fprintf(w, "211 %d 1 %d %s\r\n", n, n, group)
					case "XHDR":
						var a, b int
						fmt.Sscanf(f[2], "%d-%d", &a, &b)
						n := tinyGroups[group]
						fmt.Fprint(w, "221 follows\r\n")
						for i := a; i <= b && i <= n; i++ {
							// the same 100,000 s for every group: big posts 4 articles a second
							d := tinyEpoch.Add(time.Duration(float64(i)*100000/float64(n)) * time.Second)
							if strings.EqualFold(f[1], "Date") {
								fmt.Fprintf(w, "%d %s\r\n", i, d.Format(time.RFC1123Z))
							} else {
								fmt.Fprintf(w, "%d noise %d\r\n", i, i)
							}
						}
						fmt.Fprint(w, ".\r\n")
					case "DATE":
						fmt.Fprint(w, "111 20261205000000\r\n")
					case "QUIT":
						fmt.Fprint(w, "205 bye\r\n")
						w.Flush()
						return
					default:
						fmt.Fprint(w, "500 what\r\n")
					}
					w.Flush()
				}
			}()
		}
	}()
	return l
}

// all groups are looked up, the smaller one comes first, and the windows fit the dates
func TestPlanGroups(t *testing.T) {
	l := serveTiny(t)
	defer l.Close()
	stop := make(chan struct{})
	defer close(stop)
	go func() { // the pool logs to unbuffered channels
		for {
			select {
			case <-nntpPool.LogChan:
			case <-nntpPool.WarnChan:
			case <-stop:
				return
			}
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer logForwarders.Wait() // the log forwarders end before other tests replace Log
	defer cancel()
	var err error
	pool, err = nntpPool.New(&nntpPool.Config{Host: "127.0.0.1", Port: uint32(l.Addr().(*net.TCPAddr).Port),
		User: "u", Pass: "p", MaxConns: 8, ConnWaitTime: time.Second, IdleTimeout: 30 * time.Second}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	args.Groups = []string{"alt.binaries.big", "alt.binaries.small"}
	conf.Directsearch.BoundariesScannerTolerance = 30
	cfg := nntpDirectSearch.DirectSearchConfig{Connections: 8, Step: 20000, OverviewTimeout: 5, OverviewRetries: 3,
		BoundariesScannerStep: 500, BoundariesScannerTolerance: 30}
	targets := []time.Time{tinyEpoch.Add(40000 * time.Second), tinyEpoch.Add(50000 * time.Second), tinyEpoch.Add(60000 * time.Second)}
	plans := planGroups(ctx, cfg, targets)
	for _, p := range plans {
		if p.err != nil {
			t.Fatalf("%s: %v", p.group, p.err)
		}
		n := uint(tinyGroups[p.group])
		// the window is 40 %-60 % of the group, the center at 50 %
		if p.first > n*40/100 || p.first < n*40/100-6000 || p.last < n*60/100 || p.last > n*60/100+6000 ||
			p.center > n/2 || p.center < n/2-6000 {
			t.Errorf("%s: window %d-%d, center %d", p.group, p.first, p.last, p.center)
		}
	}
	if plans[0].group != "alt.binaries.small" || plans[1].size() <= plans[0].size()*3 {
		t.Fatalf("order: %s %d, %s %d", plans[0].group, plans[0].size(), plans[1].group, plans[1].size())
	}
}

func TestNzbDateSpanAndProbeSpacing(t *testing.T) {
	startDate, endDate = 0, 86400
	if got := probeSpacing(86400 * 100); got != 30000 { // 100 articles a second: 5 minutes
		t.Errorf("probeSpacing = %d", got)
	}
	if got := probeSpacing(1000); got != 20000 {
		t.Errorf("probeSpacing for a small range = %d", got)
	}
}
