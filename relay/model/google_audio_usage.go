package model

// NativeGoogleAudioUsage records the audio portion of a native Google prompt.
// CachedKnown prevents a missing cache breakdown from receiving a guessed discount.
// These values are set only by the native countTokens/usageMetadata decoders.
type NativeGoogleAudioUsage struct {
	// Unknown marks a prompt with audio whose receipt does not say how much of it is
	// audio. The counts are zero then.
	Unknown      bool
	Tokens       int
	CachedTokens int
	CachedKnown  bool
}
