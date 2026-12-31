package templateprint

import (
	"errors"
	"reflect"
	"slices"
)

type conditionalBlock struct {
	path   []pathStep
	calls  []call
	hide   bool
	bridge []byte
}

func collectBlocks(source []byte, markers []*marker, formatters map[string]Formatter) ([]*repetition, error) {
	type opening struct {
		marker *marker
		block  *conditionalBlock
	}
	var sections []*repetition
	var stack []opening
	for _, marker := range markers {
		for i, call := range marker.calls {
			switch call.name {
			case "showBegin", "hideBegin":
				if err := validateCalls(marker.calls[:i], formatters); err != nil {
					return nil, err
				}
				block := &conditionalBlock{path: marker.path, calls: marker.calls[:i], hide: call.name == "hideBegin"}
				stack = append(stack, opening{marker, block})
				marker.path, marker.calls = nil, nil
			case "showEnd", "hideEnd":
				if len(stack) == 0 {
					return nil, errors.New("Missing at least one showBegin or hideBegin")
				}
				open := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				bounds, bridge := blockBounds(source, open.marker, marker)
				open.block.bridge = bridge
				sections = append(sections, &repetition{body: bounds, boundaryEnd: bounds.end, condition: open.block})
				marker.path, marker.calls = nil, nil
			default:
				continue
			}
			break
		}
	}
	if len(stack) > 0 {
		return nil, errors.New("Missing at least one showEnd or hideEnd")
	}
	return sections, nil
}

// Preserve the XML around the conditional text when its interval is omitted.
// A paragraph with no content outside the interval can be omitted in full.
func blockBounds(source []byte, begin, end *marker) (span, []byte) {
	first, last := begin.spans[0], end.spans[len(end.spans)-1]
	start, stop := first.start, last.end
	left, right := first.node, last.node
	leftCDATA, rightCDATA := first.cdata, last.cdata
	if begin.paragraph != end.paragraph {
		if !begin.prefix {
			start, left, leftCDATA = begin.paragraph.start, begin.paragraph.parent, false
		}
		if !end.suffix {
			stop, right, rightCDATA = end.paragraph.end, end.paragraph.parent, false
		}
	}
	bounds := span{start, stop}
	if left == right && leftCDATA == rightCDATA {
		return bounds, nil
	}
	ancestors := map[*element]bool{}
	for node := left; node != nil; node = node.parent {
		ancestors[node] = true
	}
	var opening []*element
	common := right
	for common != nil && !ancestors[common] {
		opening = append(opening, common)
		common = common.parent
	}
	var bridge []byte
	if leftCDATA {
		bridge = append(bridge, "]]>"...)
	}
	for node := left; node != common; node = node.parent {
		bridge = append(bridge, source[node.closeStart:node.end]...)
	}
	for _, node := range slices.Backward(opening) {
		bridge = append(bridge, source[node.start:node.openEnd]...)
	}
	if rightCDATA {
		bridge = append(bridge, "<![CDATA["...)
	}
	return bounds, bridge
}

func (r *renderState) include(block *conditionalBlock) (bool, error) {
	value, _, err := r.evaluate(block.path, block.calls)
	if err != nil {
		return false, err
	}
	visible := truthy(value)
	if condition, ok := value.(conditionalValue); ok {
		visible = condition.visible()
	}
	return visible != block.hide, nil
}

func truthy(value any) bool {
	v := valueOf(value)
	switch v.Kind() {
	case reflect.Invalid:
		return false
	case reflect.Bool:
		return v.Bool()
	case reflect.String:
		return v.Len() != 0
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int() != 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return v.Uint() != 0
	case reflect.Float32, reflect.Float64:
		return v.Float() != 0
	default:
		return true
	}
}
