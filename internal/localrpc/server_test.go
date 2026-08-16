package localrpc

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestConcurrentRequestResponse(t *testing.T) {
	dir := t.TempDir()
	server, err := StartServer(dir, func(ctx context.Context, request Request) Response {
		return Response{OK: true, Results: []Result{{Name: request.Name}}}
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer server.Close(ctx)

	const count = 20
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			name := fmt.Sprintf("request-%d", index)
			response, err := Call(ctx, dir, Request{Method: "echo", Name: name})
			if err != nil {
				errs <- err
				return
			}
			if !response.OK || len(response.Results) != 1 || response.Results[0].Name != name {
				errs <- fmt.Errorf("response mismatch for %s: %+v", name, response)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
