package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"sync"
)

type record struct {
	number  uint64
	data    []byte
	reject  string
	readErr error
	event   event
}

func readLine(r *bufio.Reader, limit int) ([]byte, bool, error) {
	var line []byte
	tooLong := false
	for {
		part, err := r.ReadSlice('\n')
		if err == nil {
			part = part[:len(part)-1]
		}
		if len(part) > limit-len(line) {
			tooLong, line = true, nil
		}
		if !tooLong {
			line = append(line, part...)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, tooLong, err
		}
	}
}

func offer[T any](ctx context.Context, out chan<- T, value T) bool {
	select {
	case out <- value:
		return true
	case <-ctx.Done():
		return false
	}
}

// A slot covers a record from read through ordered consumption, including
// records waiting for a slow earlier record to finish.
func pipeline(ctx context.Context, input io.ReadCloser, cfg config, consume func(record) error) error {
	ctx, cancel := context.WithCancel(ctx)
	jobs := make(chan record, cfg.inflight)
	results := make(chan record, cfg.inflight)
	slots := make(chan struct{}, cfg.inflight)
	readerDone := make(chan struct{})
	stopRead := context.AfterFunc(ctx, func() { _ = input.Close() })
	defer func() {
		stopRead()
		cancel()
		_ = input.Close()
		<-readerDone
		for range results {
		}
	}()
	go func() {
		defer close(readerDone)
		defer close(jobs)
		r := bufio.NewReader(input)
		for number := uint64(1); offer(ctx, slots, struct{}{}); number++ {
			if ctx.Err() != nil {
				return
			}
			data, tooLong, err := readLine(r, cfg.maxLine)
			rec := record{number: number, data: data}
			if tooLong {
				rec.reject = "line_too_large"
			}
			switch {
			case err == io.EOF && len(data) == 0 && !tooLong:
				return
			case err != nil && err != io.EOF:
				rec.readErr = err
			}
			if !offer(ctx, jobs, rec) || err != nil {
				return
			}
		}
	}()
	var workers sync.WaitGroup
	for range cfg.workers {
		workers.Go(func() {
			for rec := range jobs {
				if ctx.Err() != nil {
					return
				}
				if rec.readErr == nil && rec.reject == "" {
					rec.event, rec.reject = parseEvent(rec.data, rec.number)
				}
				rec.data = nil
				if !offer(ctx, results, rec) {
					return
				}
			}
		})
	}
	go func() {
		workers.Wait()
		close(results)
	}()

	pending := make(map[uint64]record, cfg.inflight)
	next := uint64(1)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case rec, ok := <-results:
			if !ok {
				return ctx.Err()
			}
			pending[rec.number] = rec
		}
		for {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			rec, ok := pending[next]
			if !ok {
				break
			}
			delete(pending, next)
			if rec.readErr != nil {
				return &inputError{rec.readErr}
			}
			if err := consume(rec); err != nil {
				return err
			}
			<-slots
			next++
		}
	}
}

type inputError struct{ error }
