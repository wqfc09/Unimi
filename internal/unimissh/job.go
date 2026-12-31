package unimissh

import "time"

const (
	jobSubsystem       = "unimi-work-v1"
	DefaultWorkTimeout = 5 * time.Minute
	MaxWorkTimeout     = 24 * time.Hour
	JobRetention       = 30 * time.Minute
)

type jobRequest struct {
	Mirror  *JobMirror `json:"mirror,omitempty"`
	Action  string     `json:"action"`
	Token   string     `json:"token"`
	Command string     `json:"command,omitempty"`
	Cursor  int        `json:"cursor,omitempty"`
}

// JobObservation 只同步远端进度，不携带命令、输出和令牌。
type JobObservation struct {
	Mirror      *JobMirror `json:"mirror,omitempty"`
	OutputBytes int        `json:"output_bytes"`
	ExitCode    *int       `json:"exit_code,omitempty"`
}

type jobFrame struct {
	Observation *JobObservation `json:"observation,omitempty"`
	Output      []byte          `json:"output,omitempty"`
	Result      *CommandResult  `json:"result,omitempty"`
	Error       string          `json:"error,omitempty"`
	Remaining   time.Duration   `json:"remaining,omitempty"`
}
