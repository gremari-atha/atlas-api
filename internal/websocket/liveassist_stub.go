package websocket

// releaseLiveAssistForClient releases any Live Assist viewer/session owned by a disconnected client.
// The full implementation is added with the Live Assist ticket; this default is a no-op.
func (h *Hub) releaseLiveAssistForClient(client *Client) {}
