package hooks

// Common Antigravity hook stdin/stdout JSON payloads (strict camelCase protojson).

type CommonInput struct {
	ConversationID        string   `json:"conversationId"`
	WorkspacePaths        []string `json:"workspacePaths"`
	TranscriptPath        string   `json:"transcriptPath"`
	ArtifactDirectoryPath string   `json:"artifactDirectoryPath"`
	ModelName             string   `json:"modelName"`
	LastUserInput         string   `json:"lastUserInput"`
	HookEventName         string   `json:"hookEventName"`
	Cwd                   string   `json:"cwd"`
}

type ToolCallPayload struct {
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type PreToolUseInput struct {
	CommonInput
	ToolCall ToolCallPayload `json:"toolCall"`
	StepIdx  int             `json:"stepIdx"`
}

type PreToolUseOutput struct {
	Decision          string `json:"decision,omitempty"`
	Reason            string `json:"reason,omitempty"`
	SystemMessage     string `json:"systemMessage,omitempty"`
	AdditionalContext string `json:"additionalContext,omitempty"`
}

type PostToolUseInput struct {
	CommonInput
	ToolCall ToolCallPayload `json:"toolCall"`
	StepIdx  int             `json:"stepIdx"`
	Error    string          `json:"error"`
}

type PreInvocationInput struct {
	CommonInput
	InvocationNum   int `json:"invocationNum"`
	InitialNumSteps int `json:"initialNumSteps"`
}

type SystemMessageBody struct {
	SystemMessage string         `json:"systemMessage"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

type InjectedStep struct {
	SystemMessage *SystemMessageBody `json:"systemMessage,omitempty"`
}

type InjectStepsOutput struct {
	InjectSteps         []InjectedStep `json:"injectSteps,omitempty"`
	TerminationBehavior string         `json:"terminationBehavior,omitempty"`
}

type StopInput struct {
	CommonInput
	ExecutionNum       int    `json:"executionNum"`
	TerminationReason  string `json:"terminationReason"`
	Error              string `json:"error"`
	FullyIdle          *bool  `json:"fullyIdle,omitempty"`
	ContinuationActive bool   `json:"continuationActive"`
}

type StopOutput struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}
