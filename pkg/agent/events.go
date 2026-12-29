package agent

import "github.com/djhwyy/Releaf/pkg/llm"

const (
	// EventUserMessage 表示一次 Run 接收到的用户输入。
	EventUserMessage = "user_message"
	// EventTurnStart 表示 agent loop 开启新一轮。
	EventTurnStart = "turn_start"
	// EventReasoningDelta 表示模型思考内容增量（流式）。
	EventReasoningDelta = "reasoning_delta"
	// EventTextDelta 表示模型正文内容增量（流式）。
	EventTextDelta = "text_delta"
	// EventAssistantMessage 表示收到一条完整的 assistant 消息。
	EventAssistantMessage = "assistant_message"
	// EventToolStart 表示开始执行某个工具调用。
	EventToolStart       = "tool_start"
	EventBatchRejected   = "tool_batch_rejected"
	EventFinishSubmitted = "finish_submitted"
	// EventToolEnd 表示某个工具调用执行结束。
	EventToolEnd = "tool_end"
	// EventContextChanged 表示上下文发生了模型主动或系统触发的变更。
	EventContextChanged = "context_changed"
	// EventAutoCompactFailed 表示自动压缩失败（不会中断主流程）。
	EventAutoCompactFailed = "auto_compact_failed"
	// EventDone 表示 agent loop 正常结束。
	EventDone      = "done"
	EventTaskState = "task_state"
	EventReviewEnd = "review_end"
	// EventError 表示 agent loop 因错误结束。
	EventError                 = "error"
	EventPreferenceUnavailable = "preference_unavailable"
	EventMemorySelection       = "memory_selection"
)

// Event 是 agent 运行过程中向外发布的事件，可直接序列化为 JSONL 作为会话轨迹。
type Event struct {
	Model           string       `json:"model,omitempty"`
	JobID           string       `json:"job_id,omitempty"`
	Task            *TaskState   `json:"task,omitempty"`
	Type            string       `json:"type"`
	AgentID         string       `json:"agent_id,omitempty"`
	AgentType       string       `json:"agent_type,omitempty"`
	ParentTurn      int          `json:"parent_turn,omitempty"`
	Turn            int          `json:"turn,omitempty"`
	Text            string       `json:"text,omitempty"`
	ToolCallID      string       `json:"tool_call_id,omitempty"`
	ToolName        string       `json:"tool_name,omitempty"`
	Arguments       string       `json:"arguments,omitempty"`
	Result          string       `json:"result,omitempty"`
	IsError         bool         `json:"is_error,omitempty"`
	DurationMs      int64        `json:"duration_ms,omitempty"`
	Action          string       `json:"action,omitempty"`
	ViewVersion     int          `json:"view_version,omitempty"`
	Summary         string       `json:"summary,omitempty"`
	Reason          string       `json:"reason,omitempty"`
	Candidates      int          `json:"candidates,omitempty"`
	NextDirection   string       `json:"next_direction,omitempty"`
	Note            string       `json:"note,omitempty"`
	RemovedMessages int          `json:"removed_messages,omitempty"`
	KeptMessages    int          `json:"kept_messages,omitempty"`
	MessagesBefore  int          `json:"messages_before,omitempty"`
	MessagesAfter   int          `json:"messages_after,omitempty"`
	TokensBefore    int          `json:"tokens_before,omitempty"`
	TokensAfter     int          `json:"tokens_after,omitempty"`
	Message         *llm.Message `json:"message,omitempty"`
	Turns           int          `json:"turns,omitempty"`
	FinalText       string       `json:"final_text,omitempty"`
	Error           string       `json:"error,omitempty"`
	Usage           *llm.Usage   `json:"usage,omitempty"`
}
