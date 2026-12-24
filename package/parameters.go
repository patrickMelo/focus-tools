package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Type is the type of a value, as JSON Schema names it.
type Type string

const (
	String  Type = "string"
	Integer Type = "integer"
	Number  Type = "number"
	Boolean Type = "boolean"
)

// Parameter is one argument a command takes, read from a field's tags,
// which New explains.
type Parameter struct {
	Name     string
	Type     Type // of the value, or of each item in a list
	List     bool
	Help     string
	Aliases  []string
	Required bool
	Default  any // nil without one
	Choices  []string
	Minimum  *float64
	Maximum  *float64
	Clamp    bool
	Kind     string
	Subject  bool
	Position int // 0 for a flag

	field    []int
	isPaging bool // from the embedded Paging
}

// Lower case with underscores, since it also becomes a flag.
var parameterNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func readParameters(arguments reflect.Type) ([]Parameter, error) {
	if arguments.Kind() != reflect.Struct {
		return nil, fmt.Errorf("the arguments must be a struct, not %s", arguments)
	}

	var parameters []Parameter

	for _, field := range reflect.VisibleFields(arguments) {
		if field.Anonymous {
			if field.Type.Kind() != reflect.Struct {
				return nil, fmt.Errorf("%s: only structs can be embedded", field.Name)
			}

			continue
		}

		parameter, err := readParameter(field)

		if err != nil {
			return nil, fmt.Errorf("%s: %w", field.Name, err)
		}

		if len(field.Index) > 1 {
			parameter.isPaging = arguments.FieldByIndex(field.Index[:len(field.Index)-1]).Type == reflect.TypeFor[Paging]()
		}

		parameters = append(parameters, parameter)
	}

	if err := checkNames(parameters); err != nil {
		return nil, err
	}

	return parameters, checkPositions(parameters)
}

func readParameter(field reflect.StructField) (Parameter, error) {
	if !field.IsExported() {
		return Parameter{}, errors.New("the field is not exported")
	}

	name, option, _ := strings.Cut(field.Tag.Get("json"), ",")
	parameter := Parameter{
		Name:     name,
		Required: option != "omitempty",
		Help:     field.Tag.Get("help"),
		Aliases:  splitTag(field, "alias"),
		Choices:  splitTag(field, "choices"),
		Kind:     field.Tag.Get("kind"),
		field:    field.Index,
	}

	if option != "" && option != "omitempty" {
		return Parameter{}, fmt.Errorf("unknown json option %q", option)
	}

	valueType := field.Type

	if valueType.Kind() == reflect.Slice {
		parameter.List = true
		valueType = valueType.Elem()
	}

	switch valueType.Kind() {
	case reflect.String:
		parameter.Type = String
	case reflect.Int:
		parameter.Type = Integer
	case reflect.Float64:
		parameter.Type = Number
	case reflect.Bool:
		parameter.Type = Boolean
	}

	if parameter.Type == "" || parameter.List && parameter.Type == Boolean {
		return Parameter{}, fmt.Errorf("an argument cannot be a %s", field.Type)
	}

	var minimumError, maximumError, clampError, subjectError error
	parameter.Minimum, minimumError = numberTag(field, "min")
	parameter.Maximum, maximumError = numberTag(field, "max")
	parameter.Clamp, clampError = switchTag(field, "clamp")
	parameter.Subject, subjectError = switchTag(field, "subject")

	if err := errors.Join(minimumError, maximumError, clampError, subjectError); err != nil {
		return Parameter{}, err
	}

	if text, isSet := field.Tag.Lookup("position"); isSet {
		position, err := strconv.Atoi(text)

		if err != nil || position < 1 {
			return Parameter{}, fmt.Errorf("the position must be a number from 1, not %q", text)
		}

		parameter.Position = position
	}

	if err := parameter.checkTags(); err != nil {
		return Parameter{}, err
	}

	if text, isSet := field.Tag.Lookup("default"); isSet {
		if parameter.List {
			return Parameter{}, errors.New("a list cannot have a default")
		}

		value, note, problem := parameter.readItem(encode(text))

		if problem != nil || note != "" {
			return Parameter{}, fmt.Errorf("the default %q is not allowed", text)
		}

		parameter.Default = value
		parameter.Required = false
	}

	return parameter, nil
}

func (parameter Parameter) checkTags() error {
	hasRange := parameter.Minimum != nil || parameter.Maximum != nil
	isNumber := parameter.Type == Integer || parameter.Type == Number

	switch {
	case parameter.Type == Boolean && hasRange:
		return errors.New("a bool has no min or max")
	case (parameter.Type != Number || parameter.List) && !(isWhole(parameter.Minimum) && isWhole(parameter.Maximum)):
		return errors.New("min and max must be whole numbers here")
	case parameter.Minimum != nil && parameter.Maximum != nil && *parameter.Minimum > *parameter.Maximum:
		return errors.New("min is more than max")
	case parameter.Clamp && (!isNumber || parameter.List || !hasRange):
		return errors.New("clamp is for a number with a min or max")
	case (parameter.Choices != nil || parameter.Kind != "") && parameter.Type != String:
		return errors.New("choices and kind are for text")
	}

	return nil
}

func isWhole(number *float64) bool { return number == nil || *number == math.Trunc(*number) }

func splitTag(field reflect.StructField, name string) []string {
	text := field.Tag.Get(name)

	if text == "" {
		return nil
	}

	parts := strings.Split(text, ",")

	for index := range parts {
		parts[index] = strings.TrimSpace(parts[index])
	}

	return parts
}

func numberTag(field reflect.StructField, name string) (*float64, error) {
	text, isSet := field.Tag.Lookup(name)

	if !isSet {
		return nil, nil
	}

	number, isNumber := readNumber(text)

	if !isNumber {
		return nil, fmt.Errorf("the %s tag is not a number: %q", name, text)
	}

	return &number, nil
}

func switchTag(field reflect.StructField, name string) (bool, error) {
	text, isSet := field.Tag.Lookup(name)

	if isSet && text != "true" {
		return false, fmt.Errorf(`the %s tag can only be "true"`, name)
	}

	return isSet, nil
}

func checkNames(parameters []Parameter) error {
	owners := map[string]string{}

	for _, parameter := range parameters {
		for _, name := range append([]string{parameter.Name}, parameter.Aliases...) {
			if !parameterNamePattern.MatchString(name) {
				return fmt.Errorf("%q cannot be the name of an argument", name)
			}
		}

		if err := claimNames(owners, parameter.Name, parameter.Aliases); err != nil {
			return fmt.Errorf("%s: %w", parameter.Name, err)
		}
	}

	return nil
}

// checkPositions refuses what could not be told apart on the command line:
// a gap, a required argument after an optional one, or anything after a list.
func checkPositions(parameters []Parameter) error {
	positional := byPosition(parameters)

	for index, parameter := range positional {
		if parameter.Position != index+1 {
			return fmt.Errorf("%s is at position %d, where %d is next", parameter.Name, parameter.Position, index+1)
		}

		if index == 0 {
			continue
		}

		if previous := positional[index-1]; previous.List || parameter.Required && !previous.Required {
			return fmt.Errorf("%s cannot come after %s on the command line", parameter.Name, previous.Name)
		}
	}

	return nil
}

// byPosition returns the parameters that have a place on the command line,
// in that order.
func byPosition(parameters []Parameter) []Parameter {
	positional := slices.DeleteFunc(slices.Clone(parameters), func(parameter Parameter) bool { return parameter.Position == 0 })
	slices.SortStableFunc(positional, func(first, second Parameter) int { return first.Position - second.Position })

	return positional
}

// setFields puts checked values into the arguments struct.
func setFields(target reflect.Value, parameters []Parameter, values map[string]any) {
	for _, parameter := range parameters {
		value, isGiven := values[parameter.Name]

		if !isGiven {
			continue
		}

		field := target.FieldByIndex(parameter.field)

		if !parameter.List {
			field.Set(reflect.ValueOf(value).Convert(field.Type()))
			continue
		}

		items := value.([]any)
		list := reflect.MakeSlice(field.Type(), len(items), len(items))

		for index, item := range items {
			list.Index(index).Set(reflect.ValueOf(item).Convert(field.Type().Elem()))
		}

		field.Set(list)
	}
}

// Schema is the JSON Schema of the command's arguments. It is as short as it
// can be, since the model reads it with every request, and always the same,
// since a changed one can make a model server read the whole conversation
// again. That other arguments are refused is left out, as the error says it.
func (command Command) Schema() json.RawMessage {
	var schema objectWriter
	var properties objectWriter
	var required []string

	for _, parameter := range command.Parameters {
		properties.add(parameter.Name, parameter.schema())

		if parameter.Required {
			required = append(required, parameter.Name)
		}
	}

	schema.add("type", "object")
	schema.add("properties", properties.object())

	if required != nil {
		schema.add("required", required)
	}

	return schema.object()
}

func (parameter Parameter) schema() json.RawMessage {
	var schema objectWriter
	schema.add("type", parameter.Type)

	if parameter.Choices != nil {
		schema.add("enum", parameter.Choices)
	}

	minimumName, maximumName := "minimum", "maximum"

	switch {
	case parameter.List:
		minimumName, maximumName = "minItems", "maxItems"

		// What was written so far is about each item.
		items := schema.object()
		schema = objectWriter{}
		schema.add("type", "array")
		schema.add("items", items)

	case parameter.Type == String:
		minimumName, maximumName = "minLength", "maxLength"
	}

	if parameter.Help != "" {
		schema.add("description", parameter.Help)
	}

	if parameter.Default != nil {
		schema.add("default", parameter.Default)
	}

	if parameter.Minimum != nil {
		schema.add(minimumName, *parameter.Minimum)
	}

	if parameter.Maximum != nil {
		schema.add(maximumName, *parameter.Maximum)
	}

	return schema.object()
}

// objectWriter writes a JSON object with its members in the order they were
// added, which a map would lose.
type objectWriter struct {
	members []string
}

func (writer *objectWriter) add(name string, value any) {
	writer.members = append(writer.members, string(encode(name))+":"+string(encode(value)))
}

func (writer *objectWriter) object() json.RawMessage {
	return json.RawMessage("{" + strings.Join(writer.members, ",") + "}")
}

// encode writes a value that is known to be fine as JSON. It leaves <, > and
// & as they are, where json.Marshal spends six characters on each.
func encode(value any) json.RawMessage {
	var output bytes.Buffer
	encoder := json.NewEncoder(&output)
	encoder.SetEscapeHTML(false)

	if err := encoder.Encode(value); err != nil {
		panic(fmt.Sprintf("tools: %v cannot be written as JSON: %v", value, err))
	}

	return bytes.TrimSpace(output.Bytes())
}

// encodeValues writes the arguments of a call in the order of the
// parameters, so that equal calls read the same.
func encodeValues(parameters []Parameter, values map[string]any) json.RawMessage {
	var arguments objectWriter

	for _, parameter := range parameters {
		if value, isGiven := values[parameter.Name]; isGiven {
			arguments.add(parameter.Name, value)
		}
	}

	return arguments.object()
}
