package profiling

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/cedana/cedana/pkg/config"
	"github.com/cedana/cedana/pkg/style"
	"github.com/cedana/cedana/pkg/utils"
	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"
)

// Data is a struct that represents a profiling data tree.
type Data struct {
	Name       string  `json:"name"`
	Components []*Data `json:"components,omitempty"`

	Duration int64 `json:"duration,omitempty"`
	IO       int64 `json:"io,omitempty"`
	// add more othogonal fields here as needed

	Parallel    bool `json:"parallel,omitempty"`
	Redundant   bool `json:"redundant,omitempty"`
	IORedundant bool `json:"io_redundant,omitempty"`

	// Of the operation as a whole, so only of the top of the tree
	Start    time.Time `json:"start,omitzero"`
	Steps    []Step    `json:"steps,omitempty"`
	Exported bool      `json:"exported,omitempty"` // The steps went to the operation's trace and log already
}

// tree guards every Data: the goroutines of a request, such as one for each stream of a checkpoint, add to
// and count in the same tree, and an upload that outlives its request does so while it is sent.
var tree sync.Mutex

func (data *Data) add(component *Data) *Data {
	tree.Lock()
	defer tree.Unlock()
	data.Components = append(data.Components, component)
	return component
}

// addToCategory adds the component to that of the category's name, which it makes if there is none.
func (data *Data) addToCategory(name string, component *Data) (category, added *Data) {
	tree.Lock()
	defer tree.Unlock()
	i := slices.IndexFunc(data.Components, func(c *Data) bool { return c.Name == name })
	if i < 0 {
		i = len(data.Components)
		data.Components = append(data.Components, &Data{Name: name})
	}
	category = data.Components[i]
	category.Components = append(category.Components, component)
	return category, component
}

// Finish turns the tree into the list that is sent and shown.
func Finish(data *Data) {
	tree.Lock()
	defer tree.Unlock()
	clean(data)
	flatten(data)
}

// flatten flattens the profiling data into a single list of components.
// This is such that the duration of each component is purely the time spent in that component
// excluding the time spent in its children.
func flatten(data *Data) {
	components := data.Components
	data.Components = make([]*Data, 0, len(components))

	for _, component := range components {

		if !(component.Parallel || component.Redundant) { // only consider duration of serial components in calculating remainder
			data.Duration -= component.Duration
		}

		flatten(component)

		data.Components = append(data.Components, component)
		data.Components = append(data.Components, component.Components...)
		component.Components = nil
	}

	// If the data has exactly 0 duration, then it was just a category wrapper for its components.
	// so we append its name to the name of its children.

	if data.Duration == 0 && data.Name != "" {
		for _, component := range data.Components {
			component.Name = data.Name + ":" + component.Name
		}
	}
}

// clean collapses any empty wrappers in the profiling data.
// Empty wrappers are those that have no duration, no IO, no name, and only components.
func clean(data *Data) {
	length := len(data.Components)
	if length == 0 {
		return
	}

	newComponents := make([]*Data, 0, length)

	for i := range length {
		component := data.Components[i]

		clean(component)

		if component.Duration == 0 && component.IO == 0 && component.Name == "" {
			newComponents = append(newComponents, component.Components...)
		} else {
			newComponents = append(newComponents, component)
		}
	}

	data.Components = newComponents
}

// Print prints the profiling data in a very readable format.
func Print(data *Data, categoryColors ...map[string]text.Colors) {
	var totalDuration time.Duration
	var totalIO int64

	tableWriter := table.NewWriter()
	tableWriter.SetStyle(style.TableStyle)
	tableWriter.SetOutputMirror(os.Stdout)

	categoryDuration := make(map[string]time.Duration)
	categoryIO := make(map[string]int64)
	categoryIORedundant := make(map[string]bool)
	precision := config.Global.Profiling.Precision

	for _, p := range data.Components {
		if p.Duration == 0 && p.IO == 0 {
			continue
		}
		categoryName, name := utils.SimplifyFuncName(p.Name)

		category := style.WarningColors.Sprint(categoryName)
		if len(categoryColors) > 0 {
			if theme, ok := categoryColors[0][categoryName]; ok {
				category = theme.Sprint(categoryName)
			}
		}

		duration := time.Duration(p.Duration)
		durationStr := DurationStr(duration, precision)
		io := p.IO
		ioStr := utils.SizeStr(io)
		if p.Parallel || p.Redundant {
			durationStr = style.DisabledColors.Sprint(durationStr + "──┤")
			duration = 0 // Don't count parallel durations towards total
		}
		if p.Redundant || p.IORedundant {
			ioStr = style.DisabledColors.Sprint(ioStr)
			io = 0 // Don't count redundant IO towards total
		}
		totalDuration += duration
		totalIO += io

		if categoryName != "" {
			categoryDuration[category] += duration
			categoryIO[category] += io
			if p.Redundant || p.IORedundant {
				categoryIORedundant[category] = categoryIO[category] == 0
			} else {
				categoryIORedundant[category] = false
			}
		} else {
			categoryDuration[style.DisabledColors.Sprint("other")] += duration
			other := style.DisabledColors.Sprint("other")
			categoryIO[other] += io
			if p.Redundant || p.IORedundant {
				categoryIORedundant[other] = categoryIO[other] == 0
			} else {
				categoryIORedundant[other] = false
			}
		}

		tableWriter.AppendRow([]any{
			durationStr,
			category,
			ioStr,
			style.DisabledColors.Sprint(name),
		})
	}

	tableWriter.AppendFooter([]any{
		DurationStr(totalDuration, precision),
		"",
		utils.SizeStr(totalIO),
		fmt.Sprintf("%s (total)", data.Name),
	})
	tableWriter.SetColumnConfigs([]table.ColumnConfig{
		{Number: 1, Align: text.AlignRight, AlignHeader: text.AlignRight, AlignFooter: text.AlignRight},
		{Number: 2, Align: text.AlignLeft, AlignHeader: text.AlignLeft, AlignFooter: text.AlignLeft},
		{Number: 3, Align: text.AlignRight, AlignHeader: text.AlignRight, AlignFooter: text.AlignRight},
		{Number: 4, Align: text.AlignLeft, AlignHeader: text.AlignLeft, AlignFooter: text.AlignLeft},
	})

	if config.Global.Profiling.Detailed {
		tableWriter.Render()
	}

	if len(categoryDuration) > 1 {
		if config.Global.Profiling.Detailed {
			fmt.Println()
		}
		tableWriter = table.NewWriter()
		tableWriter.SetStyle(style.TableStyle)
		tableWriter.SetOutputMirror(os.Stdout)

		for category, duration := range categoryDuration {
			percentage := (float64(duration) / float64(totalDuration)) * 100
			ioStr := utils.SizeStr(categoryIO[category])
			if categoryIORedundant[category] {
				ioStr = style.DisabledColors.Sprint(ioStr)
			}
			tableWriter.AppendRow([]any{
				DurationStr(duration, precision),
				fmt.Sprintf("%.2f%%", percentage),
				ioStr,
				category,
			})
		}

		tableWriter.AppendFooter([]any{
			DurationStr(totalDuration, precision),
			"",
			utils.SizeStr(totalIO),
			fmt.Sprintf("%s (total)", data.Name),
		})
		tableWriter.SetColumnConfigs([]table.ColumnConfig{
			{Number: 1, Align: text.AlignRight, AlignHeader: text.AlignRight, AlignFooter: text.AlignRight},
			{Number: 2, Align: text.AlignRight, AlignHeader: text.AlignRight, AlignFooter: text.AlignRight},
			{Number: 3, Align: text.AlignRight, AlignHeader: text.AlignRight, AlignFooter: text.AlignRight},
			{Number: 4, Align: text.AlignLeft, AlignHeader: text.AlignLeft, AlignFooter: text.AlignLeft},
		})
		tableWriter.Render()
	}

	fmt.Println()
}

func WriteJSON(path string, data *Data) error {
	bytes, err := json.Marshal(data)
	if err != nil {
		return err
	}

	return os.WriteFile(path, bytes, 0o644)
}
