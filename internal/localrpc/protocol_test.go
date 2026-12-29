package localrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"procctl/process"
)

// serve 在临时数据目录上启动 RPC 服务，测试结束时关闭。
func serve(t *testing.T, handler Handler) string {
	t.Helper()
	dir := t.TempDir()
	server, err := StartServer(dir, handler)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return dir
}

func testContext(t *testing.T, timeout time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	return ctx
}

// sendRaw 绕过客户端直接写入 payload，返回服务端的响应。
func sendRaw(t *testing.T, dir, payload string) Response {
	t.Helper()
	conn, err := dial(testContext(t, 5*time.Second), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	var response Response
	if err := json.NewDecoder(conn).Decode(&response); err != nil {
		t.Fatal(err)
	}
	return response
}

// 请求与响应的全部字段都要原样到达对端，客户端自行填写的版本号会被改为协议版本。
func TestCallRoundTripsEveryField(t *testing.T) {
	started := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	want := Response{
		OK:    false,
		Error: "部分失败",
		Results: []Result{
			{Name: "api", Action: "changed", Started: true},
			{Name: "db", Error: "停止超时"},
		},
		Status: &StatusPayload{
			SchemaVersion: 2, ControllerPID: 42, State: "RUNNING", ConfigFile: "/opt/p.yml", UpdatedAt: started,
			Processes: []process.ProcessSnapshot{{
				Name: "api", DisplayName: "接口", Enabled: true, Phase: process.PhaseBackoff, DesiredState: process.DesiredUp,
				Health: process.HealthUnknown, PID: -1, Generation: 3, StartedAt: started, RestartCount: 2,
				LastExit: &process.ExitInfo{Code: 7, At: started}, LastError: "进程退出，退出码 7",
			}},
		},
	}
	received := make(chan Request, 1)
	dir := serve(t, func(_ context.Context, request Request) Response {
		received <- request
		return want
	})
	got, err := Call(testContext(t, 5*time.Second), dir, Request{Version: 99, Method: "stop", Name: "进程 一"})
	if err != nil {
		t.Fatal(err)
	}
	if request := <-received; request != (Request{Version: ProtocolVersion, Method: "stop", Name: "进程 一"}) {
		t.Fatalf("request = %+v", request)
	}
	want.Version = ProtocolVersion
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("response changed in transit:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

// 版本不符或格式错误的请求在传输层拒绝，不能进入 handler。
func TestServerRejectsBadRequestsBeforeHandler(t *testing.T) {
	dir := serve(t, func(context.Context, Request) Response {
		t.Error("handler must not see a rejected request")
		return Response{OK: true}
	})
	for payload, want := range map[string]string{
		`{"version":2,"method":"ping"}` + "\n": "不支持的 RPC 版本: 2",
		`{"method":"ping"}` + "\n":             "不支持的 RPC 版本: 0",
		`not json` + "\n":                      "解析请求失败",
		`{"version":"one"}` + "\n":             "解析请求失败",
		`[]` + "\n":                            "解析请求失败",
	} {
		response := sendRaw(t, dir, payload)
		if response.OK || response.Version != ProtocolVersion || !strings.Contains(response.Error, want) {
			t.Errorf("payload %q: response = %+v, want error %q", payload, response, want)
		}
	}
}

// 连接后不发请求就断开的客户端不能影响后续请求。
func TestServerSurvivesClientsThatHangUp(t *testing.T) {
	dir := serve(t, func(context.Context, Request) Response { return Response{OK: true} })
	for i := 0; i < 5; i++ {
		conn, err := dial(testContext(t, 5*time.Second), dir)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
	}
	if response, err := Call(testContext(t, 5*time.Second), dir, Request{Method: "ping"}); err != nil || !response.OK {
		t.Fatalf("server is unhealthy after clients hung up: %+v, %v", response, err)
	}
}

func TestStartServerRequiresHandler(t *testing.T) {
	if _, err := StartServer(t.TempDir(), nil); err == nil {
		t.Fatal("a nil handler must be rejected")
	}
}

// 关闭时取消正在处理的请求，并把它的结果写回客户端，而不是直接断开。
func TestCloseCancelsInFlightRequestAndDeliversResponse(t *testing.T) {
	dir := t.TempDir()
	entered := make(chan struct{})
	server, err := StartServer(dir, func(ctx context.Context, _ Request) Response {
		close(entered)
		<-ctx.Done()
		return ErrorResponse(ctx.Err())
	})
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		response Response
		err      error
	}
	result := make(chan outcome, 1)
	ctx := testContext(t, 10*time.Second)
	go func() {
		response, err := Call(ctx, dir, Request{Method: "slow"})
		result <- outcome{response, err}
	}()
	<-entered
	if err := server.Close(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-result
	if got.err != nil || got.response.OK || !strings.Contains(got.response.Error, "canceled") {
		t.Fatalf("in-flight request got %+v, %v", got.response, got.err)
	}
}

// 不响应取消的 handler 不能让关闭无限等待；端点随后仍可由新的服务占用。
func TestCloseHonorsDeadlineAndReleasesEndpoint(t *testing.T) {
	dir := t.TempDir()
	entered, release := make(chan struct{}), make(chan struct{})
	server, err := StartServer(dir, func(context.Context, Request) Response {
		close(entered)
		<-release
		return Response{OK: true}
	})
	if err != nil {
		t.Fatal(err)
	}
	callDone := make(chan struct{})
	ctx := testContext(t, 10*time.Second)
	go func() {
		defer close(callDone)
		_, _ = Call(ctx, dir, Request{Method: "stuck"})
	}()
	<-entered
	if err := server.Close(testContext(t, 100*time.Millisecond)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close = %v, want deadline exceeded", err)
	}
	close(release)
	<-callDone
	if err := server.Close(ctx); err != nil {
		t.Fatalf("second Close = %v", err)
	}

	replacement, err := StartServer(dir, func(context.Context, Request) Response { return Response{OK: true} })
	if err != nil {
		t.Fatalf("endpoint is still taken after close: %v", err)
	}
	defer replacement.Close(ctx)
	if response, err := Call(ctx, dir, Request{Method: "ping"}); err != nil || !response.OK {
		t.Fatalf("replacement server: %+v, %v", response, err)
	}
}

// 不同数据目录的控制器互不可见。
func TestEndpointsAreIsolatedByDataDirectory(t *testing.T) {
	reply := func(name string) Handler {
		return func(context.Context, Request) Response { return Response{OK: true, Results: []Result{{Name: name}}} }
	}
	first, second := serve(t, reply("first")), serve(t, reply("second"))
	for dir, want := range map[string]string{first: "first", second: "second"} {
		response, err := Call(testContext(t, 5*time.Second), dir, Request{Method: "who"})
		if err != nil || len(response.Results) != 1 || response.Results[0].Name != want {
			t.Errorf("%s answered %+v, %v", want, response, err)
		}
	}
}

func TestErrorResponse(t *testing.T) {
	if got := ErrorResponse(errors.New("boom")); got.OK || got.Error != "boom" || got.Version != ProtocolVersion {
		t.Errorf("ErrorResponse = %+v", got)
	}
	if got := ErrorResponse(nil); got.OK || got.Error != "" {
		t.Errorf("ErrorResponse(nil) = %+v", got)
	}
}

// 连上之后不发请求的客户端（或本机的端口扫描程序）不能拖慢控制器关闭。
func TestCloseDropsIdleConnections(t *testing.T) {
	dir := t.TempDir()
	server, err := StartServer(dir, func(context.Context, Request) Response { return Response{OK: true} })
	if err != nil {
		t.Fatal(err)
	}
	conn, err := dial(testContext(t, 5*time.Second), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(`{"version":`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // 等服务端接受连接并开始读取
	started := time.Now()
	if err := server.Close(testContext(t, requestReadTimeout+5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > requestReadTimeout/2 {
		t.Errorf("close took %s", elapsed)
	}
}

// 对端不是同一协议版本的控制器（升级后新旧版本并存）时，客户端要明确报告，而不是按自己的理解解读响应。
func TestCallRejectsResponseOfAnotherProtocolVersion(t *testing.T) {
	dir := t.TempDir()
	listener, cleanup, err := listen(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			// 读完请求再应答，响应的版本号比协议版本高一。
			_, _ = bufio.NewReader(conn).ReadBytes('\n')
			_ = json.NewEncoder(conn).Encode(Response{Version: ProtocolVersion + 1, OK: true})
			_ = conn.Close()
		}
	}()
	response, err := Call(testContext(t, 5*time.Second), dir, Request{Method: "status"})
	if err == nil || !strings.Contains(err.Error(), "不支持的 RPC 响应版本: 2") {
		t.Fatalf("response = %+v, err = %v", response, err)
	}
	if response.OK {
		t.Errorf("版本不符的响应不得被采信: %+v", response)
	}
}
