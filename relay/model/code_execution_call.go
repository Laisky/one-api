package model

// CodeExecutionCall describes one run of a provider's code execution observed on a converted
// answer. Like WebSearchCall it is response-only metadata and never billing evidence.
type CodeExecutionCall struct {
	// ID is the provider's identifier of the run, or one that the gateway made.
	ID       string `json:"id"`
	Language string `json:"language,omitempty"`
	Code     string `json:"code"`
	// Output is what the code printed, or the error message of a run that failed.
	Output string `json:"output,omitempty"`
	// Status is WebSearchCallCompleted or WebSearchCallFailed.
	Status string `json:"status,omitempty"`
}
