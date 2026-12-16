package main

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
)

func run() error {
	n, err := newNode()
	if err != nil {
		return err
	}
	defer func() {
		n.unicast.close()
		n.multicast.close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	//
	servers := make(chan netip.AddrPort, 1)
	go func() {
		for ctx.Err() == nil {
			//3 сек на попытку узнать ip сервера курса
			lookup, stop := context.WithTimeout(ctx, 3*time.Second)
			addr, err := resolveServer(lookup)
			stop()
			if err == nil {
				servers <- addr
				return
			}
			//если не получилось ждем 10 сек перед повтором 
			timer := time.NewTimer(10 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()

	app, err := newUIApp(n, cancel, servers)
	if err != nil {
		return err
	}

	ebiten.SetWindowSize(winW, winH)
	ebiten.SetWindowTitle("Змейка по сети")
	ebiten.SetWindowResizingMode(ebiten.WindowResizingModeEnabled)
	if err := ebiten.RunGame(app); err != nil {
		return err
	}
	if n.key.name != "" && n.leaving == nil {
		n.leave()
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}