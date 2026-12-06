package main

import (
	"errors"
	"fmt"
	"syscall"

	"optid/internal/config"
	"optid/internal/metrics"
)

// pressureEvents returns a channel that receives when the kernel reports stall
// above a threshold, so the idle daemon can sleep long and still react fast.
func pressureEvents(c *config.Config) (<-chan struct{}, error) {
	ep, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		return nil, err
	}
	var errs []error
	added := 0
	for i, pct := range []float64{c.Thresholds.CPU, c.Thresholds.Memory, c.Thresholds.IO} {
		name := metrics.ResourceNames[i]
		fd, err := syscall.Open("/proc/pressure/"+name, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err == nil {
			// Unprivileged triggers require a window that is a multiple of 2 s.
			const window = 2_000_000
			_, err = syscall.Write(fd, fmt.Appendf(nil, "some %d %d\x00", int(pct/100*window), window))
			if err == nil {
				err = syscall.EpollCtl(ep, syscall.EPOLL_CTL_ADD, fd, &syscall.EpollEvent{Events: syscall.EPOLLPRI, Fd: int32(fd)})
			}
			if err != nil {
				syscall.Close(fd)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		added++ // the descriptor stays open for the life of the trigger
	}
	if added == 0 {
		syscall.Close(ep)
		return nil, errors.Join(errs...)
	}
	ch := make(chan struct{}, 1)
	go func() {
		var ev [metrics.NumResources]syscall.EpollEvent
		for {
			_, err := syscall.EpollWait(ep, ev[:], -1)
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if err != nil {
				return
			}
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}()
	return ch, errors.Join(errs...)
}
