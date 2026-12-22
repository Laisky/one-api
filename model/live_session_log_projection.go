package model

// liveFinalLog is an explicit immutable journal projection, not an ORM entity.
// Preserve the previous payload field names for already-persisted terminal logs.
// Database-generated ID, UUID and updated_at are deliberately not journaled.
type liveFinalLog struct {
	UserId             int         `json:"user_id"`
	UserUUID           *string     `json:"user_uuid"`
	CreatedAt          int64       `json:"created_at"`
	Type               int         `json:"type"`
	Content            string      `json:"content"`
	Username           string      `json:"username"`
	TokenName          string      `json:"token_name"`
	TokenUUID          *string     `json:"token_uuid"`
	ModelName          string      `json:"model_name"`
	OriginModelName    string      `json:"origin_model_name"`
	Quota              int         `json:"quota"`
	PromptTokens       int         `json:"prompt_tokens"`
	CompletionTokens   int         `json:"completion_tokens"`
	ChannelId          int         `json:"channel"`
	ChannelUUID        *string     `json:"channel_uuid"`
	RequestId          string      `json:"request_id"`
	TraceId            string      `json:"trace_id"`
	ElapsedTime        int64       `json:"elapsed_time"`
	IsStream           bool        `json:"is_stream"`
	SystemPromptReset  bool        `json:"system_prompt_reset"`
	CachedPromptTokens int         `json:"cached_prompt_tokens"`
	Metadata           LogMetadata `json:"metadata,omitempty"`
}

func newLiveFinalLog(entry Log) liveFinalLog {
	return liveFinalLog{
		UserId:             entry.UserId,
		UserUUID:           entry.UserUUID,
		CreatedAt:          entry.CreatedAt,
		Type:               entry.Type,
		Content:            entry.Content,
		Username:           entry.Username,
		TokenName:          entry.TokenName,
		TokenUUID:          entry.TokenUUID,
		ModelName:          entry.ModelName,
		OriginModelName:    entry.OriginModelName,
		Quota:              entry.Quota,
		PromptTokens:       entry.PromptTokens,
		CompletionTokens:   entry.CompletionTokens,
		ChannelId:          entry.ChannelId,
		ChannelUUID:        entry.ChannelUUID,
		RequestId:          entry.RequestId,
		TraceId:            entry.TraceId,
		ElapsedTime:        entry.ElapsedTime,
		IsStream:           entry.IsStream,
		SystemPromptReset:  entry.SystemPromptReset,
		CachedPromptTokens: entry.CachedPromptTokens,
		Metadata:           entry.Metadata,
	}
}

func (p liveFinalLog) log() Log {
	return Log{
		UserId:             p.UserId,
		UserUUID:           p.UserUUID,
		CreatedAt:          p.CreatedAt,
		Type:               p.Type,
		Content:            p.Content,
		Username:           p.Username,
		TokenName:          p.TokenName,
		TokenUUID:          p.TokenUUID,
		ModelName:          p.ModelName,
		OriginModelName:    p.OriginModelName,
		Quota:              p.Quota,
		PromptTokens:       p.PromptTokens,
		CompletionTokens:   p.CompletionTokens,
		ChannelId:          p.ChannelId,
		ChannelUUID:        p.ChannelUUID,
		RequestId:          p.RequestId,
		TraceId:            p.TraceId,
		ElapsedTime:        p.ElapsedTime,
		IsStream:           p.IsStream,
		SystemPromptReset:  p.SystemPromptReset,
		CachedPromptTokens: p.CachedPromptTokens,
		Metadata:           p.Metadata,
	}
}
