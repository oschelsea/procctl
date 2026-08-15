package model

// ProcessStatus 进程状态。
type ProcessStatus int

const (
	// Stopped 未启动。
	Stopped ProcessStatus = iota
	// Running 运行中。
	Running
	// Crashed 已崩溃。
	Crashed
)

// String 返回状态名称。
func (s ProcessStatus) String() string {
	switch s {
	case Stopped:
		return "STOPPED"
	case Running:
		return "RUNNING"
	case Crashed:
		return "CRASHED"
	}
	return "UNKNOWN"
}

// Text 返回状态的中文描述。
func (s ProcessStatus) Text() string {
	switch s {
	case Stopped:
		return "已停止"
	case Running:
		return "运行中"
	case Crashed:
		return "已崩溃"
	}
	return "未知"
}
