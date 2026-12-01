package turnfmt

import (
	"fmt"

	"github.com/alexschlessinger/pollytool/llm"
)

// BudgetDetails is how a request is sized: the model's window, the input
// budget and the output limit, and whether a provider's rejection set the
// budget.
type BudgetDetails struct {
	Window, Input, Response int
	Learned                 bool
}

// Details returns the rows that say how the next request is sized, where
// compaction starts, and which model summarizes.
func (b *BudgetDetails) Details(compactModel string) []string {
	if b == nil {
		return nil
	}
	var rows []string
	if b.Window > 0 {
		rows = append(rows, "window: "+HumanizeTokens(b.Window))
	}
	if b.Input > 0 {
		budget := HumanizeTokens(b.Input)
		if b.Learned {
			budget += " (provider limit)"
		}
		rows = append(rows, "input budget: "+budget,
			fmt.Sprintf("compacts at: %s (%d%%)", HumanizeTokens(llm.CompactionPoint(b.Input)), llm.CompactionPoint(100)))
	} else {
		rows = append(rows, "input budget: unlimited", "compacts: on a provider rejection")
	}
	output := "provider default"
	if b.Response > 0 {
		output = HumanizeTokens(b.Response)
	}
	model := "session model"
	if compactModel != "" {
		model = llm.ModelName(compactModel)
	}
	return append(rows, "output limit: "+output, "compaction model: "+model, "")
}
