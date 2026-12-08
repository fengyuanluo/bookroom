package model

// KosyncError is the error payload of the KOReader sync protocol.
type KosyncError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// KosyncProgress represents a stored KOReader sync position.
type KosyncProgress struct {
	Device     *string
	DeviceId   *string
	Document   *string
	Percentage *float64
	Progress   *string
	Timestamp  *int64
}

// KosyncProgressIn is a position update pushed by a KOReader client.
type KosyncProgressIn struct {
	Device     string
	DeviceId   *string
	Document   string
	Metadata   *map[string]any
	Percentage float64
	Progress   string
}

// KosyncPutResult acknowledges a stored KOReader sync position.
type KosyncPutResult struct {
	Document  string
	Timestamp int64
}
