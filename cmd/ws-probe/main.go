// ws-probe checks the public new-order feed without credentials or seller output.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"formawatch/internal/market/ws"
)

func main() {
	platform := flag.String("platform", "pc", "public subscription platform")
	crossplay := flag.Bool("crossplay", true, "request crossplay")
	window := flag.Duration("wait", 30*time.Second, "total probe window")
	flag.Parse()
	switch *platform {
	case "pc", "ps4", "xbox", "mobile":
	case "switch":
		*crossplay = false
	default:
		fmt.Fprintln(os.Stderr, "invalid platform")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *window)
	defer cancel()
	client := ws.New("FormaWatch/0.5.0 (public protocol probe)", http.DefaultClient, 10*time.Second, time.Second)
	client.SetSubscriptions([]ws.Subscription{{Platform: *platform, Crossplay: *crossplay}})
	done := make(chan struct{})
	events := make(chan ws.Event, 1)
	go func() {
		defer close(done)
		client.Run(ctx, func(e ws.Event) {
			select {
			case events <- e:
			default:
			}
		}, nil)
	}()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var previous ws.State
	for {
		select {
		case e := <-events:
			fmt.Printf("valid order side=%s item_id_present=%t platform=%s crossplay_present=%t status_present=%t rank_present=%t per_trade_present=%t\n",
				e.Side, e.ItemID != "", e.User.Platform, e.User.Crossplay != nil, e.User.Status != "", e.Rank != nil, e.PerTrade != nil)
			cancel()
			<-done
			return
		case <-tick.C:
			s := client.Status()
			if s.State != previous {
				fmt.Printf("state=%s handshake=%t confirmed=%d detail=%s\n", s.State, !s.LastHandshake.IsZero(), s.Subscriptions, s.Error)
				previous = s.State
			}
			if s.Error != "" {
				cancel()
				<-done
				os.Exit(1)
			}
		case <-done:
			s := client.Status()
			fmt.Fprintf(os.Stderr, "probe ended without an event (acknowledged=%t received=%d invalid=%d)\n", !s.LastConnected.IsZero(), s.Received, s.Invalid)
			os.Exit(1)
		}
	}
}
