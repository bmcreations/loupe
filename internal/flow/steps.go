package flow

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"

	"github.com/bmcreations/loupe/internal/target"
	"go.yaml.in/yaml/v3"
)

var appID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*(\.[A-Za-z0-9_-]+)*$`)

func (p *parser) steps(list *yaml.Node, times int) ([]Step, error) {
	if list.Kind != yaml.SequenceNode || len(list.Content) == 0 {
		return nil, at(list, "expected a nonempty list of steps")
	}
	// An attempt can start on the screen left by the previous one.
	if times > 1 {
		for _, item := range slices.Backward(list.Content) {
			if item.Kind != yaml.MappingNode || len(item.Content) != 2 {
				break
			}
			action := item.Content[0].Value
			if action != "sleep" {
				p.afterTap = p.afterTap || action == "tap"
				break
			}
		}
	}
	var steps []Step
	for _, item := range list.Content {
		if item.Kind != yaml.MappingNode || len(item.Content) != 2 {
			return nil, at(item, "expected one action per step")
		}
		action, arg := item.Content[0], item.Content[1]
		step := Step{Line: action.Line}
		if action.Value == "retry" {
			if times != 0 {
				return nil, at(action, "nested retry is not allowed")
			}
			fields, err := mapping(arg, "times", "steps")
			if err != nil {
				return nil, err
			}
			if fields["times"] == nil || fields["steps"] == nil {
				return nil, at(action, "retry requires times and steps")
			}
			step.Times, err = number(fields["times"], 1, 5)
			if err != nil {
				return nil, err
			}
			step.Steps, err = p.steps(fields["steps"], step.Times)
			if err != nil {
				return nil, err
			}
		} else {
			p.count += max(1, times)
			if p.count > maxSteps {
				return nil, at(action, "more than 500 steps after expansion")
			}
			if err := p.compile(&step, action, arg); err != nil {
				return nil, err
			}
			// The sequence handler passes each encoded action to /api/input.
			encoded, err := json.Marshal(step.Input)
			if err != nil || len(encoded) > 64<<10 {
				return nil, at(action, "encoded input exceeds 64 KiB")
			}
			step.InputBytes = len(encoded)
			if action.Value != "sleep" {
				p.afterTap = action.Value == "tap"
			}
		}
		steps = append(steps, step)
	}
	return steps, nil
}

func number(n *yaml.Node, low, high int) (int, error) {
	v, err := strconv.Atoi(n.Value)
	if !scalar(n) || err != nil || v < low || v > high {
		return 0, at(n, fmt.Sprintf("expected an integer from %d to %d", low, high))
	}
	return v, nil
}

// These are flow fields, not a pass-through for arbitrary /api/input bodies.
var selectors = []string{"id", "text", "desc", "contains", "textOnly", "index", "waitMs"}

var actionFields = map[string][]string{
	"launch":    {"package", "expect", "waitMs"},
	"terminate": {"package"},
	"openURL":   {"url"},
	"tap":       append([]string{"x", "y"}, selectors...),
	"longPress": append([]string{"x", "y", "ms"}, selectors...),
	"swipe":     {"x", "y", "x2", "y2", "ms"},
	"scroll":    {"direction", "until", "find", "max", "x", "y", "ms"},
	"text":      {"text"},
	"key":       {"keycode"},
	"button":    {"button"},
	"rotate":    {"to"},
	"expect":    selectors,
	"sleep":     {"ms"},
}

var shorthand = map[string]string{
	"launch": "package", "terminate": "package", "openURL": "url", "text": "text", "key": "keycode",
	"button": "button", "rotate": "to", "sleep": "ms", "scroll": "direction", "expect": "text",
}

const (
	defaultExpectMs = 10000
	maxExpectMs     = 120000
)

func fieldValue(action, field string, n *yaml.Node) (any, error) {
	switch field {
	case "x", "y", "x2", "y2", "keycode", "index":
		return number(n, 0, 1<<31-1)
	case "to":
		return number(n, 0, 3)
	case "max":
		return number(n, 1, 30)
	case "ms":
		if action == "longPress" {
			return number(n, 1, 10000)
		}
		return number(n, 1, target.MaxMatchWaitMs)
	case "waitMs":
		if action == "expect" || action == "launch" {
			return number(n, 1, maxExpectMs)
		}
		return number(n, 1, target.MaxMatchWaitMs)
	case "contains", "textOnly":
		if !scalar(n) || (n.Value != "true" && n.Value != "false") {
			return nil, at(n, "expected true or false")
		}
		return n.Value == "true", nil
	case "find":
		fields, err := mapping(n, "id", "text", "desc", "contains", "textOnly", "index")
		if err != nil {
			return nil, err
		}
		if fields["id"] == nil && fields["text"] == nil && fields["desc"] == nil {
			return nil, at(n, "find requires id, text or desc")
		}
		return convert("find", fields, selectors)
	}
	if !scalar(n) {
		return nil, at(n, "expected a nonempty scalar")
	}
	return n.Value, nil
}

func convert(action string, fields map[string]*yaml.Node, order []string) (map[string]any, error) {
	input := map[string]any{}
	for _, field := range order {
		if n := fields[field]; n != nil {
			value, err := fieldValue(action, field, n)
			if err != nil {
				return nil, err
			}
			input[field] = value
		}
	}
	return input, nil
}

func (p *parser) compile(step *Step, action, arg *yaml.Node) error {
	name := action.Value
	allowed, ok := actionFields[name]
	if !ok {
		return at(action, "unknown flow action")
	}
	var fields map[string]*yaml.Node
	if field := shorthand[name]; field != "" && scalar(arg) {
		fields = map[string]*yaml.Node{field: arg}
	} else {
		var err error
		fields, err = mapping(arg, allowed...)
		if err != nil {
			return err
		}
	}
	input, err := convert(name, fields, allowed)
	if err != nil {
		return err
	}
	input["action"] = name
	step.Input = input
	switch name {
	case "openURL", "text", "key", "button", "sleep", "scroll":
		if field := shorthand[name]; input[field] == nil {
			return at(action, "missing "+field)
		}
	}
	switch name {
	case "launch", "terminate":
		if pkg := fields["package"]; pkg != nil {
			if !appID.MatchString(pkg.Value) {
				return at(pkg, "invalid package identifier")
			}
		} else if p.app != "" {
			input["package"] = p.app
		} else {
			return at(action, "set app or package")
		}
		if input["expect"] != nil || input["waitMs"] != nil {
			ready := map[string]any{"ms": defaultExpectMs}
			if expect := fields["expect"]; expect != nil {
				if len(expect.Value) > 256 {
					return at(expect, "launch expect exceeds 256 bytes")
				}
				ready["expect"] = expect.Value
			}
			if input["waitMs"] != nil {
				ready["ms"] = input["waitMs"]
			}
			delete(input, "expect")
			delete(input, "waitMs")
			input["ready"] = ready
		}
	case "openURL":
		if target.CheckURL(fields["url"].Value) != nil {
			return at(fields["url"], "invalid URL")
		}
	case "tap", "longPress", "expect":
		if input["x"] != nil || input["y"] != nil {
			if input["x"] == nil || input["y"] == nil || hasSelector(fields) {
				return at(action, "provide x and y or a selector")
			}
			return nil
		}
		if input["id"] == nil && input["text"] == nil && input["desc"] == nil {
			return at(action, "expected id, text or desc")
		}
		match := input
		delete(match, "action")
		step.Input = map[string]any{"action": name, "match": match}
		if ms := match["ms"]; ms != nil {
			step.Input["ms"] = ms
			delete(match, "ms")
		}
		if name == "expect" {
			step.Input["action"] = "wait"
			step.WaitMs = defaultExpectMs
			if ms, ok := match["waitMs"].(int); ok {
				step.WaitMs = ms
			}
			match["waitMs"] = min(step.WaitMs, target.MaxMatchWaitMs)
			if p.afterTap && match["text"] != nil && match["id"] == nil && match["desc"] == nil {
				p.warn(action, "expect may match text on the screen being left after a tap. Use an id unique to the destination")
			}
		}
	case "swipe":
		for _, field := range []string{"x", "y", "x2", "y2"} {
			if input[field] == nil {
				return at(action, "swipe requires x, y, x2 and y2")
			}
		}
	case "scroll":
		if !slices.Contains([]string{"up", "down", "left", "right"}, fields["direction"].Value) {
			return at(fields["direction"], "invalid scroll direction")
		}
		if until := fields["until"]; until != nil && until.Value != "edge" {
			return at(until, "expected edge")
		}
		if (input["x"] == nil) != (input["y"] == nil) {
			return at(action, "scroll requires both x and y for a point")
		}
	case "button":
		if !slices.Contains([]string{"back", "home", "recents", "lock", "appSwitcher"}, fields["button"].Value) {
			return at(fields["button"], "unknown button")
		}
	case "sleep":
		input["action"] = "wait"
	}
	return nil
}

func hasSelector(fields map[string]*yaml.Node) bool {
	for _, key := range selectors {
		if fields[key] != nil {
			return true
		}
	}
	return false
}
