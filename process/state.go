package process

import "time"

type Phase string

const (
	PhaseStopped           Phase = "STOPPED"
	PhaseWaitingDependency Phase = "WAITING_DEPENDENCY"
	PhaseStarting          Phase = "STARTING"
	PhaseRunning           Phase = "RUNNING"
	PhaseStopping          Phase = "STOPPING"
	PhaseStopFailed        Phase = "STOP_FAILED"
	PhaseBackoff           Phase = "BACKOFF"
	PhaseFailed            Phase = "FAILED"
)

type DesiredState string

const (
	DesiredDown DesiredState = "DOWN"
	DesiredUp   DesiredState = "UP"
)

type HealthState string

const (
	HealthDisabled  HealthState = "DISABLED"
	HealthUnknown   HealthState = "UNKNOWN"
	HealthHealthy   HealthState = "HEALTHY"
	HealthUnhealthy HealthState = "UNHEALTHY"
)

type ExitInfo struct {
	Code     int       `json:"code"`
	At       time.Time `json:"at"`
	Expected bool      `json:"expected"`
}

type ProcessSnapshot struct {
	Name          string       `json:"name"`
	DisplayName   string       `json:"displayName"`
	Enabled       bool         `json:"enabled"`
	Phase         Phase        `json:"status"`
	DesiredState  DesiredState `json:"desiredState"`
	Health        HealthState  `json:"health"`
	PID           int          `json:"pid"`
	Generation    uint64       `json:"generation"`
	StartedAt     time.Time    `json:"startedAt,omitempty"`
	UpdatedAt     time.Time    `json:"updatedAt"`
	RestartCount  int          `json:"restartCount"`
	NextRestartAt time.Time    `json:"nextRestartAt,omitempty"`
	LastExit      *ExitInfo    `json:"lastExit,omitempty"`
	LastError     string       `json:"lastError,omitempty"`
}

func (s ProcessSnapshot) Ready() bool {
	return s.Phase == PhaseRunning && (s.Health == HealthDisabled || s.Health == HealthHealthy)
}

type ProcessOperationResult struct {
	Name string
	Err  error
}
