package localrpc

import (
	"time"

	"procctl/process"
)

const ProtocolVersion = 1

type Request struct {
	Version int    `json:"version"`
	Method  string `json:"method"`
	Name    string `json:"name,omitempty"`
}

type Response struct {
	Version int            `json:"version"`
	OK      bool           `json:"ok"`
	Error   string         `json:"error,omitempty"`
	Status  *StatusPayload `json:"status,omitempty"`
	Results []Result       `json:"results,omitempty"`
}

type Result struct {
	Name  string `json:"name"`
	Error string `json:"error,omitempty"`
	// Action 与 Started 仅 reload 使用：对该进程的处理方式（process.ReloadAction），以及是否被本次重载启动。
	Action  string `json:"action,omitempty"`
	Started bool   `json:"started,omitempty"`
}

type StatusPayload struct {
	SchemaVersion int                       `json:"schemaVersion"`
	ControllerPID int                       `json:"controllerPid"`
	State         string                    `json:"state"`
	ConfigFile    string                    `json:"configFile"`
	UpdatedAt     time.Time                 `json:"updatedAt"`
	Processes     []process.ProcessSnapshot `json:"processes"`
}

func ErrorResponse(err error) Response {
	message := ""
	if err != nil {
		message = err.Error()
	}
	return Response{Version: ProtocolVersion, OK: false, Error: message}
}
