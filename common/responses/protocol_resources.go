package responses

// ProtocolResourceReferences never assigns semantics from another dialect to
// an unknown extension. Only the current operation's resource-bearing positions
// participate in local authorization.
func ProtocolResourceReferences(body map[string]any, operation string) []ResourceReference {
	if operation != "responses" {
		return MediaResourceReferences(body, operation)
	}
	refs := InputResourceReferences(body["input"])
	refs = append(refs, ToolResourceReferences(body["tools"])...)
	if id, ok := body["conversation"].(string); ok {
		addReference(&refs, "conversation", "conversation", id)
	} else {
		addReference(&refs, "conversation", "conversation.id", object(body["conversation"])["id"])
	}
	return refs
}
