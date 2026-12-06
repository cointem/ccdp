package agent

import "ccdp/internal/protocol"

func inputMessageID(inputID string) string {
	return protocol.InputMessageID(protocol.InputID(inputID))
}
