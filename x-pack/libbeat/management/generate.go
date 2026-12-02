// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package management

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/elastic-agent-client/v7/pkg/client"
	"github.com/elastic/elastic-agent-client/v7/pkg/proto"

	"github.com/elastic/beats/v7/libbeat/common/reload"
)

const celInputPrefix = "cel-"

// syntheticsInputPrefix is the policy input type prefix of Heartbeat synthetics monitors
// (synthetics/http, synthetics/browser, ...).
const syntheticsInputPrefix = "synthetics/"

// DefaultNamespaceName is the fallback default namespace for data stream info
var DefaultNamespaceName = "default"

// DefaultDatasetName is the fallback default dataset for data stream info
var DefaultDatasetName = "generic"

// ===========
// Config Transformation Registry
// ===========

// ConfigTransform is the global registry value for beat's config transformation callback
var ConfigTransform = TransformRegister{}

// TransformRegister is a hack that allows an individual beat to set a transform function
// so the V2 controller can perform beat-specific config transformations.
// This is mostly done this way so we can avoid mixing up code with different licenses,
// as this is entirely xpack/Elastic License code, and the normal beat init process happens in libbeat.
// This is fairly simple, as only one beat will ever register a callback.
type TransformRegister struct {
	transformFunc func(*proto.UnitExpectedConfig, *client.AgentInfo) ([]*reload.ConfigWithMeta, error)
}

// SetTransform sets a transform function callback
func (r *TransformRegister) SetTransform(transform func(*proto.UnitExpectedConfig, *client.AgentInfo) ([]*reload.ConfigWithMeta, error)) {
	r.transformFunc = transform
}

// Transform sets a transform function callback
func (r *TransformRegister) Transform(
	cfg *proto.UnitExpectedConfig, agentInfo *client.AgentInfo) ([]*reload.ConfigWithMeta, error) {
	// If no transform is registered, fallback to a basic setup
	if r.transformFunc == nil {
		streamList, err := CreateInputsFromStreams(cfg, "log", agentInfo)
		if err != nil {
			return nil, fmt.Errorf("error creating input list from fallback function: %w", err)
		}
		// format for the reloadable list needed bythe cm.Reload() method
		configList, err := CreateReloadConfigFromInputs(streamList)
		if err != nil {
			return nil, fmt.Errorf("error creating reloader config: %w", err)
		}
		return configList, nil
	}

	return r.transformFunc(cfg, agentInfo)
}

// ===========
// Public config transformation
// ===========

// handleSimpleConfig perform the necessary checks and transformations in the raw
// config for the simple configuration case (no `streams` key in the config).
//
// Currently only the the `filestream` input is supported for the simple config.
func handleSimpleConfig(raw *proto.UnitExpectedConfig) (map[string]any, error) {
	m := raw.Source.AsMap()
	kind, ok := m["type"].(string)
	if !ok {
		return nil, fmt.Errorf("unexpected type for 'type', got %T", m["type"])
	}
	if kind != "filestream" {
		return nil, fmt.Errorf("the only supported type is 'filestream', got: %q", kind)
	}

	// The unit source doubles as the stream source here, so its processors are
	// the global ones that injectGlobalProcesssors adds.
	delete(m, "processors")

	return m, nil
}

// CreateInputsFromStreams breaks down the raw Expected config into an array of individual inputs/modules from the Streams values
// that can later be formatted into the reloader's ConfigWithMetaData and sent to an individual beat/
// This also performs the basic task of inserting module-level add_field processors into the inputs/modules.
func CreateInputsFromStreams(raw *proto.UnitExpectedConfig, defaultDataStreamType string, agentInfo *client.AgentInfo, defaultProcessors ...mapstr.M) ([]map[string]any, error) {
	// If there are no streams, we fall into the 'simple input config' case,
	// this means the key configuration values are on the root level instead of
	// an element in the `streams` array.
	if raw.GetStreams() == nil {
		streamSource, err := handleSimpleConfig(raw)
		if err != nil {
			return []map[string]any{}, err
		}

		// Create stream rules with all the defaults and an empty streams struct.
		streamSource, err = createStreamRules(raw, streamSource, &proto.Stream{}, defaultDataStreamType, agentInfo, defaultProcessors...)
		if err != nil {
			return nil, fmt.Errorf("error creating stream rules for a simple config (empty streams array): %w", err)
		}

		return []map[string]any{streamSource}, nil
	}
	inputs := make([]map[string]any, len(raw.GetStreams()))

	for iter, stream := range raw.GetStreams() {
		streamSource := raw.GetStreams()[iter].GetSource().AsMap()
		streamSource, err := createStreamRules(raw, streamSource, stream, defaultDataStreamType, agentInfo, defaultProcessors...)
		if err != nil {
			return nil, fmt.Errorf("error creating stream rules: %w", err)
		}

		// integration package data resides in the raw.Meta field.
		// Add this data to cel inputs
		id, ok := streamSource["id"].(string)
		if ok && id != "" && strings.HasPrefix(id, celInputPrefix) {
			if raw.Meta != nil && raw.Meta.Package != nil {
				packageData := make(map[string]string)
				packageData["name"] = raw.Meta.Package.Name
				packageData["version"] = raw.Meta.Package.Version
				streamSource["package"] = packageData
			}
		}
		inputs[iter] = streamSource
	}

	return inputs, nil
}

func CreateInputsFromStreamsForReceiver(raw *proto.UnitExpectedConfig, defaultDataStreamType string, agentInfo *client.AgentInfo) ([]map[string]any, error) {
	if raw.GetStreams() == nil {
		streamSource, err := handleSimpleConfig(raw)
		if err != nil {
			return []map[string]any{}, err
		}

		streamSource, err = createStreamRulesForReceiver(raw, streamSource, &proto.Stream{}, defaultDataStreamType, agentInfo)
		if err != nil {
			return nil, fmt.Errorf("error creating stream rules for a simple config (empty streams array): %w", err)
		}

		return []map[string]any{streamSource}, nil
	}

	inputs := make([]map[string]any, len(raw.GetStreams()))
	for iter, stream := range raw.GetStreams() {
		streamSource := raw.GetStreams()[iter].GetSource().AsMap()
		streamSource, err := createStreamRulesForReceiver(raw, streamSource, stream, defaultDataStreamType, agentInfo)
		if err != nil {
			return nil, fmt.Errorf("error creating stream rules: %w", err)
		}

		id, ok := streamSource["id"].(string)
		if ok && id != "" && strings.HasPrefix(id, celInputPrefix) {
			if raw.Meta != nil && raw.Meta.Package != nil {
				packageData := make(map[string]string)
				packageData["name"] = raw.Meta.Package.Name
				packageData["version"] = raw.Meta.Package.Version
				streamSource["package"] = packageData
			}
		}
		inputs[iter] = streamSource
	}

	return inputs, nil
}

func createStreamRulesForReceiver(raw *proto.UnitExpectedConfig, streamSource map[string]any, stream *proto.Stream, defaultDataStreamType string, agentInfo *client.AgentInfo) (map[string]any, error) {
	// Heartbeat routes browser/api sub-datasets (browser.network, ...) per
	// event through its own add_data_stream processor, so for synthetics inputs
	// we don't inject a fixed index or a processor rewriting data_stream.*.
	// We hand Heartbeat the data_stream setting instead, as the process runtime
	// does.
	isSynthetics := strings.HasPrefix(raw.GetType(), syntheticsInputPrefix)
	dsType, dataset, namespace := metadataFromDatastreamValues(defaultDataStreamType, raw, stream)

	_, hasIndex := streamSource["index"]
	switch {
	case isSynthetics:
		// Always hand Heartbeat the data_stream, even next to an explicit
		// index: Heartbeat sets data_stream.* from it and only lets the index
		// override where the event is written, as in the process runtime.
		streamSource["data_stream"] = syntheticsDataStream(raw, stream)
	case hasIndex:
		// an explicit index takes precedence, data_stream would be ignored.
		delete(streamSource, "data_stream")
	default:
		streamSource = injectIndexStream(defaultDataStreamType, raw, stream, streamSource)
	}

	// Global processors from the input config are still injected individually.
	streamSource = injectGlobalProcesssors(raw, streamSource)

	// Replace injectAgentInfoRule + injectStreamProcessors with a single
	// add_agent_metadata processor.
	if agentInfo == nil {
		streamSource, err := injectStreamProcessors(raw, defaultDataStreamType, stream, streamSource, !isSynthetics, nil)
		if err != nil {
			return nil, fmt.Errorf("error injecting stream processors: %w", err)
		}
		return streamSource, nil
	}

	proc := generateAgentMetadataProcessor(
		agentInfo,
		raw.GetId(),
		stream.GetId(),
		dsType,
		dataset,
		namespace,
		!isSynthetics,
	)

	streamSource["processors"] = prependProcessors(streamSource, []any{proc})
	return streamSource, nil
}

// CreateReloadConfigFromInputs turns a raw input/module list into the ConfigWithMeta type used by the reloader interface
func CreateReloadConfigFromInputs(raw []map[string]any) ([]*reload.ConfigWithMeta, error) {
	// format for the reloadable list needed bythe cm.Reload() method
	configList := make([]*reload.ConfigWithMeta, len(raw))

	for iter := range raw {
		uconfig, err := conf.NewConfigFrom(raw[iter])
		if err != nil {
			return nil, fmt.Errorf("error in conversion to conf.C: %w", err)
		}
		configList[iter] = &reload.ConfigWithMeta{Config: uconfig}
	}
	return configList, nil
}

// ===========
// config injection
// ===========

// convinence method for wrapping all the stream transformations needed by the shipper and other inputs
func createStreamRules(raw *proto.UnitExpectedConfig, streamSource map[string]any, stream *proto.Stream, defaultDataStreamType string, agentInfo *client.AgentInfo, defaultProcessors ...mapstr.M) (map[string]any, error) {

	// if the index explicitly set it takes precedence
	if _, exists := streamSource["index"]; exists {
		// we must delete the existing `data_stream` field, otherwise `index` is ignored.
		delete(streamSource, "data_stream")
	} else {
		streamSource = injectIndexStream(defaultDataStreamType, raw, stream, streamSource)
	}

	// the order of building the processors is important
	// prepend is used to ensure that the processors defined directly on the stream
	// come last in the order as they take priority over the others as they are the
	// most specific to this one stream

	// 1. global processors
	streamSource = injectGlobalProcesssors(raw, streamSource)

	// 2. agentInfo
	streamSource, err := injectAgentInfoRule(streamSource, agentInfo)
	if err != nil {
		return nil, fmt.Errorf("error injecting agent processors: %w", err)
	}

	// 3. stream processors
	streamSource, err = injectStreamProcessors(raw, defaultDataStreamType, stream, streamSource, true, defaultProcessors)
	if err != nil {
		return nil, fmt.Errorf("error injecting stream processors: %w", err)
	}

	// now the order of the processors on this input is as follows
	// 1. stream processors
	// 2. agentInfo processors
	// 3. global processors
	// 4. stream specific processors

	return streamSource, nil
}

// Emulates the InjectAgentInfoRule and InjectHeadersRule ast rules
// adds processors for agent-related metadata
func injectAgentInfoRule(inputs map[string]any, agentInfo *client.AgentInfo) (map[string]any, error) {
	// upstream API can sometimes return a nil agent info
	if agentInfo == nil {
		return inputs, nil
	}
	var processors []any

	processors = append(processors, generateAddFieldsProcessor(
		mapstr.M{"id": agentInfo.ID, "snapshot": agentInfo.Snapshot, "version": agentInfo.Version},
		"elastic_agent"))
	processors = append(processors, generateAddFieldsProcessor(
		mapstr.M{"id": agentInfo.ID},
		"agent"))
	if len(agentInfo.Tags) > 0 {
		processors = append(processors, generateAddTagsProcessor(slices.Clone(agentInfo.Tags)))
	}

	inputs["processors"] = prependProcessors(inputs, processors)

	return inputs, nil
}

// injectGlobalProcesssors re-injects any global processors into the individual streams
func injectGlobalProcesssors(expected *proto.UnitExpectedConfig, stream map[string]any) map[string]any {
	globalProcFound, ok := expected.GetSource().GetFields()["processors"]
	if !ok {
		return stream
	}
	globalList, ok := globalProcFound.AsInterface().([]any)
	if !ok {
		return stream
	}
	// copy global processors to ensure that each stream gets its own copy
	// if the stream doesn't have any processors it will take the slice as the new value
	// without copying its possible that the processors appended to the streams will be shared
	newProcs := prependProcessors(stream, append([]any{}, globalList...))
	stream["processors"] = newProcs
	return stream
}

// injectIndexStream is an emulation of the InjectIndexProcessor AST code
// this adds the `index` field, based on the data_stream info we get from the config
func injectIndexStream(defaultDataStreamType string, expected *proto.UnitExpectedConfig, streamExpected *proto.Stream, stream map[string]any) map[string]any {
	streamType, dataset, namespace := metadataFromDatastreamValues(defaultDataStreamType, expected, streamExpected)
	index := fmt.Sprintf("%s-%s-%s", streamType, dataset, namespace)
	stream["index"] = index
	return stream
}

// syntheticsDataStream returns the data_stream setting for a synthetics stream.
// It only carries the values set in the policy, so Heartbeat applies its own
// defaults (type synthetics, the monitor type as dataset) for the rest, as in
// the process runtime. Input-level values win over stream-level ones, as in
// stdfields.UnnestStream.
func syntheticsDataStream(raw *proto.UnitExpectedConfig, stream *proto.Stream) map[string]any {
	unitDS, streamDS := raw.GetDataStream(), stream.GetDataStream()
	ds := map[string]any{}
	for key, value := range map[string]string{
		"type":      cmp.Or(unitDS.GetType(), streamDS.GetType()),
		"dataset":   cmp.Or(unitDS.GetDataset(), streamDS.GetDataset()),
		"namespace": cmp.Or(unitDS.GetNamespace(), streamDS.GetNamespace()),
	} {
		if value != "" {
			ds[key] = value
		}
	}
	return ds
}

// injectStreamProcessors is an emulation of the InjectStreamProcessorRule AST code
// this adds a variety of processors for metadata related to the dataset and input config.
// When includeDataStream is false, the data_stream and event.dataset fields are left alone
// (the beat sets them itself, as Heartbeat does for synthetics).
func injectStreamProcessors(expected *proto.UnitExpectedConfig, defaultDataStreamType string, streamExpected *proto.Stream, stream map[string]any, includeDataStream bool, defaultProcessors []mapstr.M) (map[string]any, error) {
	// 1. start by "repairing" config to add any missing fields
	// logic from datastreamTypeFromInputNode
	procInputType, procInputDataset, procInputNamespace := metadataFromDatastreamValues(defaultDataStreamType, expected, streamExpected)

	var processors = []any{}

	for _, p := range defaultProcessors {
		if len(p) == 0 {
			continue
		}
		processors = append(processors, p)
	}

	// In V1, AST injects input_id at the input level and not the stream level,
	// for reasons I can't understand, as it just ends up shuffling it around
	// to individual metricsets anyway, at least on metricbeat
	if expectedID := expected.GetId(); expectedID != "" {
		inputID := generateAddFieldsProcessor(mapstr.M{"input_id": expectedID}, "@metadata")
		processors = append(processors, inputID)
	}

	// 2. Actually add the processors
	if includeDataStream {
		// namespace
		datastream := generateAddFieldsProcessor(mapstr.M{"dataset": procInputDataset,
			"namespace": procInputNamespace, "type": procInputType}, "data_stream")
		processors = append(processors, datastream)

		// dataset
		event := generateAddFieldsProcessor(mapstr.M{"dataset": procInputDataset}, "event")
		processors = append(processors, event)
	}

	// source stream
	if streamID := streamExpected.GetId(); streamID != "" {
		sourceStream := generateAddFieldsProcessor(mapstr.M{"stream_id": streamID}, "@metadata")
		processors = append(processors, sourceStream)
	}

	// prepend with existing processors
	// streams processors should be first as other processors might adjust values in those fields
	stream["processors"] = prependProcessors(stream, processors)

	return stream, nil
}

// ===========
// Config Processors
// ===========

// This generates an opaque config blob used by all the beats
// This has to handle both universal config changes and changes specific to the beats
// This is a replacement for the AST code that lived in V1
func generateBeatConfig(unitRaw *proto.UnitExpectedConfig, agentInfo *client.AgentInfo) ([]*reload.ConfigWithMeta, error) {

	// Generate the config that's unique to a beat
	metaConfig, err := ConfigTransform.Transform(unitRaw, agentInfo)
	if err != nil {
		return nil, fmt.Errorf("error transforming config for beats: %w", err)
	}
	return metaConfig, nil
}

// ===========
// helpers
// ===========

func generateAddFieldsProcessor(fields mapstr.M, target string) mapstr.M {
	return mapstr.M{
		"add_fields": mapstr.M{
			"fields": fields,
			"target": target,
		},
	}
}

func generateAddTagsProcessor(tags []string) mapstr.M {
	return mapstr.M{
		"add_tags": mapstr.M{
			"tags": tags,
		},
	}
}

// generateAgentMetadataProcessor builds the add_agent_metadata processor. The data_stream
// block is optional because it overwrites data_stream.* and event.dataset on every event.
func generateAgentMetadataProcessor(agentInfo *client.AgentInfo, inputID, streamID, dataStreamType, dataset, namespace string, includeDataStream bool) mapstr.M {
	cfg := mapstr.M{
		"elastic_agent": mapstr.M{
			"id":       agentInfo.ID,
			"snapshot": agentInfo.Snapshot,
			"version":  agentInfo.Version,
		},
	}
	if includeDataStream {
		cfg["data_stream"] = mapstr.M{
			"dataset":   dataset,
			"namespace": namespace,
			"type":      dataStreamType,
		}
	}
	if inputID != "" {
		cfg["input_id"] = inputID
	}
	if streamID != "" {
		cfg["stream_id"] = streamID
	}
	if len(agentInfo.Tags) > 0 {
		cfg["tags"] = slices.Clone(agentInfo.Tags)
	}
	return mapstr.M{"add_agent_metadata": cfg}
}

// prependProcessors takes an existing input or stream-level config, extracts any existing processors in the config,
// and appends them to a new list of configs. Mostly a helper to deal with all the typecasting
func prependProcessors(existingConfig map[string]any, newProcs []any) []any {
	currentProcs, ok := existingConfig["processors"]
	if !ok {
		return newProcs
	}
	currentList, ok := currentProcs.([]any)
	if !ok {
		return newProcs
	}
	return append(newProcs, currentList...)
}

// metadataFromDatastreamValues takes the various data_stream values from across the expected config and returns a set of "good" that can be used to add fields
// to the final beat config. The underlying logic follows a series of steps:
// 1) start with a set of default values, including the specified defaultDataStream
// 2) set the values based on the data_stream fields at the input level (i.e, the UnitExpectedConfig)
// 3) set the values based on the data_stream fields at the stream level (i.e., the proto.Stream)
// This returns: type, dataset, namespace
func metadataFromDatastreamValues(defaultDataStreamType string, expected *proto.UnitExpectedConfig, streamExpected *proto.Stream) (string, string, string) {
	// type
	setType := defaultDataStreamType
	if newType := streamExpected.GetDataStream().GetType(); newType != "" {
		setType = newType
	}
	// if we get a unit-level value, but it's the default, don't overwrite
	if newType := expected.GetDataStream().GetType(); newType != "" && newType != defaultDataStreamType {
		setType = newType
	}

	// dataset
	setDataset := DefaultDatasetName
	if newDataset := streamExpected.GetDataStream().GetDataset(); newDataset != "" {
		setDataset = newDataset
	}
	if newDataset := expected.GetDataStream().GetDataset(); newDataset != "" && newDataset != DefaultDatasetName {
		setDataset = newDataset
	}

	// namespace
	setNamespace := DefaultNamespaceName
	if newNamespace := streamExpected.GetDataStream().GetNamespace(); newNamespace != "" {
		setNamespace = newNamespace
	}
	if newNamespace := expected.GetDataStream().GetNamespace(); newNamespace != "" && newNamespace != DefaultNamespaceName {
		setNamespace = newNamespace
	}

	return setType, setDataset, setNamespace
}

// GroupByOutputs generates the output config, including shuffling around the `type` key
// In V1, this was done by the groupByOutputs function buried in the AST init
func GroupByOutputs(outCfg *proto.UnitExpectedConfig) (*reload.ConfigWithMeta, error) {
	// We still need to emulate the InjectHeadersRule AST code,
	// I don't think we can get the `Headers()` data reported by the AgentInfo()
	sourceMap := outCfg.GetSource().AsMap()
	outputType := outCfg.GetType()
	if outputType == "" {
		return nil, fmt.Errorf("output config does not have a configured type field")
	}
	formattedOut := mapstr.M{
		outputType: sourceMap,
	}
	uconfig, err := conf.NewConfigFrom(formattedOut)
	if err != nil {
		return nil, fmt.Errorf("error creating reloader config for output: %w", err)
	}

	return &reload.ConfigWithMeta{Config: uconfig}, nil
}
