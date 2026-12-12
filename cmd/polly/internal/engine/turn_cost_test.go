package engine

import "github.com/alexschlessinger/pollytool/messages"

func turnUsageTestMessage(in, out int, cost ...float64) messages.ChatMessage {
	msg := messages.ChatMessage{Role: messages.MessageRoleAssistant}
	msg.SetTokenUsage(in, out)
	if len(cost) > 0 {
		msg.SetReportedCost(cost[0])
	}
	return msg
}
