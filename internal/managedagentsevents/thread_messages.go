package managedagentsevents

type ThreadEndpoint struct {
	ID   string
	Name string
}

type ThreadMessage struct {
	ID            string       `json:"id"`
	Type          string       `json:"type"`
	ThreadID      string       `json:"session_thread_id"`
	To            string       `json:"to_session_thread_id,omitempty"`
	ToAgentName   string       `json:"to_agent_name,omitempty"`
	From          string       `json:"from_session_thread_id,omitempty"`
	FromAgentName string       `json:"from_agent_name,omitempty"`
	OriginalID    string       `json:"original_event_id,omitempty"`
	Content       []ThreadText `json:"content"`
}

type ThreadText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func ThreadMessagePair(primary, child ThreadEndpoint, id, mirrorID, text string, fromChild bool) (ThreadMessage, ThreadMessage) {
	content := []ThreadText{{Type: "text", Text: text}}
	main := ThreadMessage{ID: id, ThreadID: primary.ID, Content: content}
	mirror := ThreadMessage{ID: mirrorID, ThreadID: child.ID, OriginalID: id, Content: content}
	if fromChild {
		main.Type, main.From, main.FromAgentName = "agent.thread_message_received", child.ID, child.Name
		mirror.Type, mirror.To, mirror.ToAgentName = "agent.thread_message_sent", primary.ID, primary.Name
	} else {
		main.Type, main.To, main.ToAgentName = "agent.thread_message_sent", child.ID, child.Name
		mirror.Type, mirror.From, mirror.FromAgentName = "agent.thread_message_received", primary.ID, primary.Name
	}

	return main, mirror
}
