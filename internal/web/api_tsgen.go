package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/grimm"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

type tsNamedType struct {
	tsName string
	goType reflect.Type
}

type tsSSEVariant struct {
	eventName string
	dataType  string
}

type tsSSEStreamSpec struct {
	unionName string
	mapName   string
	variants  []tsSSEVariant
}

// apiTypeRegistry lists every Go wire struct exported to internal/web/ts/api/types.gen.ts,
// in deterministic order. Nested struct types used as fields must also be registered here
// (before or after their parent) so every reference resolves to a named TS interface.
var apiTypeRegistry = []tsNamedType{
	// Core / shared APIs
	{tsName: "SQLRequest", goType: reflect.TypeFor[sqlRequest]()},
	{tsName: "SQLColumn", goType: reflect.TypeFor[sqlColumn]()},
	{tsName: "SQLResponse", goType: reflect.TypeFor[sqlResponse]()},
	{tsName: "UploadAttachmentRequest", goType: reflect.TypeFor[uploadAttachmentRequest]()},
	{tsName: "UploadAttachmentResponse", goType: reflect.TypeFor[uploadAttachmentResponse]()},
	{tsName: "MarkWhatsNewSeenRequest", goType: reflect.TypeFor[markWhatsNewSeenRequest]()},
	{tsName: "PageLoadReport", goType: reflect.TypeFor[pageLoadReport]()},
	{tsName: "ResolveLoginIncidentRequest", goType: reflect.TypeFor[resolveLoginIncidentRequest]()},
	{tsName: "PushSubscriptionKeys", goType: reflect.TypeFor[pushSubscriptionKeys]()},
	{tsName: "SavePushSubscriptionRequest", goType: reflect.TypeFor[savePushSubscriptionRequest]()},
	{tsName: "SavePushSubscriptionResponse", goType: reflect.TypeFor[savePushSubscriptionResponse]()},

	// Grimm session & worker APIs
	{tsName: "GrimmCreateSessionRequest", goType: reflect.TypeFor[grimm.NewSession]()},
	{tsName: "GrimmCreateSessionResponse", goType: reflect.TypeFor[grimmCreateSessionResponse]()},
	{tsName: "GrimmUpdateSessionRequest", goType: reflect.TypeFor[grimm.SessionUpdate]()},
	{tsName: "GrimmWorktreeDiffResponse", goType: reflect.TypeFor[grimmWorktreeDiffResponse]()},
	{tsName: "GrimmArchiveSessionRequest", goType: reflect.TypeFor[grimmArchiveSessionRequest]()},
	{tsName: "GrimmArchiveSessionResponse", goType: reflect.TypeFor[grimmArchiveSessionResponse]()},
	{tsName: "GrimmMessageRequest", goType: reflect.TypeFor[grimmMessageRequest]()},
	{tsName: "GrimmMessageResponse", goType: reflect.TypeFor[grimmMessageResponse]()},
	{tsName: "GrimmPresenceRequest", goType: reflect.TypeFor[grimmPresenceRequest]()},
	{tsName: "GrimmWorkerMessageRequest", goType: reflect.TypeFor[grimmWorkerMessageRequest]()},
	{tsName: "GrimmMessageTextResponse", goType: reflect.TypeFor[grimmMessageTextResponse]()},
	{tsName: "GrimmArchiveWorkersResponse", goType: reflect.TypeFor[grimmArchiveWorkersResponse]()},
	{tsName: "GrimmDirectiveAddRequest", goType: reflect.TypeFor[grimmDirectiveAddRequest]()},
	{tsName: "GrimmDirectiveAddResponse", goType: reflect.TypeFor[grimmDirectiveAddResponse]()},
	{tsName: "GrimmReadFileRequest", goType: reflect.TypeFor[grimmReadFileRequest]()},
	{tsName: "GrimmReadFileResponse", goType: reflect.TypeFor[grimmReadFileResponse]()},
	{tsName: "GrimmWorkflowRequestEdit", goType: reflect.TypeFor[grimm.WorkflowRequestEdit]()},

	// Workflow proposal & run APIs used by Grimm
	{tsName: "WorkflowLaunchSecretSubmission", goType: reflect.TypeFor[workflow.LaunchSecretSubmission]()},
	{tsName: "WorkflowSecretSubmission", goType: reflect.TypeFor[workflow.SecretSubmission]()},
	{tsName: "DecideProposalRequest", goType: reflect.TypeFor[decideProposalRequest]()},
	{tsName: "DecideProposalResponse", goType: reflect.TypeFor[decideProposalResponse]()},
	{tsName: "ApproveProposalsBatchRequest", goType: reflect.TypeFor[approveProposalsBatchRequest]()},
	{tsName: "ApproveProposalsBatchResult", goType: reflect.TypeFor[approveProposalsBatchResult]()},
	{tsName: "ApproveProposalsBatchResponse", goType: reflect.TypeFor[approveProposalsBatchResponse]()},
	{tsName: "ReplyToRunRequest", goType: reflect.TypeFor[replyToRunRequest]()},
	{tsName: "SubmitRunSecretsRequest", goType: reflect.TypeFor[submitRunSecretsRequest]()},

	// Burst devbox proposal & management APIs
	{tsName: "DevboxRepoSpec", goType: reflect.TypeFor[devbox.RepoSpec]()},
	{tsName: "DevboxReadinessCheck", goType: reflect.TypeFor[hostclient.ReadinessCheck]()},
	{tsName: "DevboxReadinessReport", goType: reflect.TypeFor[hostclient.ReadinessReport]()},
	{tsName: "ProposeDevboxRequest", goType: reflect.TypeFor[proposeDevboxRequest]()},
	{tsName: "ProposeDevboxResponse", goType: reflect.TypeFor[proposeDevboxResponse]()},
	{tsName: "ApproveDevboxProposalRequest", goType: reflect.TypeFor[approveDevboxProposalRequest]()},
	{tsName: "ApproveDevboxProposalResponse", goType: reflect.TypeFor[approveDevboxProposalResponse]()},
	{tsName: "AddDevboxRepoRequest", goType: reflect.TypeFor[addDevboxRepoRequest]()},
	{tsName: "AddDevboxRepoResponse", goType: reflect.TypeFor[addDevboxRepoResponse]()},
	{tsName: "VerifyDevboxResponse", goType: reflect.TypeFor[verifyDevboxResponse]()},

	// Devbox monitoring (/hosts#devboxes): GET /api/devboxes and its stream
	{tsName: "DevboxesPayload", goType: reflect.TypeFor[devboxesPayload]()},
	{tsName: "DevboxView", goType: reflect.TypeFor[devboxView]()},
	{tsName: "DevboxEventView", goType: reflect.TypeFor[devboxEventView]()},
	{tsName: "DevboxRunView", goType: reflect.TypeFor[devboxRunView]()},

	// Grimm SSE event payloads
	{tsName: "GrimmThreadDelta", goType: reflect.TypeFor[grimmThreadDelta]()},
	{tsName: "GrimmStreamStateEvent", goType: reflect.TypeFor[grimmStreamStateEvent]()},
	{tsName: "GrimmStreamThreadEvent", goType: reflect.TypeFor[grimmStreamThreadEvent]()},
	{tsName: "GrimmStreamBusEvent", goType: reflect.TypeFor[grimmStreamBusEvent]()},
	{tsName: "GrimmStreamActivityEvent", goType: reflect.TypeFor[grimmStreamActivityEvent]()},
	{tsName: "GrimmStreamWorkflowRunsEvent", goType: reflect.TypeFor[grimmStreamWorkflowRunsEvent]()},
	{tsName: "GrimmStreamDevboxProposalsEvent", goType: reflect.TypeFor[grimmStreamDevboxProposalsEvent]()},
	{tsName: "GrimmNowRunningItem", goType: reflect.TypeFor[grimmNowRunningItem]()},
	{tsName: "GrimmSessionConnection", goType: reflect.TypeFor[grimmSessionConnection]()},
	{tsName: "GrimmStreamNowEvent", goType: reflect.TypeFor[grimmStreamNowEvent]()},
	{tsName: "GrimmStreamHostResourcesEvent", goType: reflect.TypeFor[grimmStreamHostResourcesEvent]()},
	{tsName: "GrimmWorkerStreamEntriesEvent", goType: reflect.TypeFor[grimmWorkerStreamEntriesEvent]()},
}

var apiSSEStreams = []tsSSEStreamSpec{
	{
		unionName: "GrimmSessionSSEEvent",
		mapName:   "GrimmSessionSSEEventMap",
		variants: []tsSSEVariant{
			{eventName: "state", dataType: "GrimmStreamStateEvent"},
			{eventName: "thread", dataType: "GrimmStreamThreadEvent"},
			{eventName: "bus", dataType: "GrimmStreamBusEvent"},
			{eventName: "activity", dataType: "GrimmStreamActivityEvent"},
			{eventName: "workflow_runs", dataType: "GrimmStreamWorkflowRunsEvent"},
			{eventName: "devbox_proposals", dataType: "GrimmStreamDevboxProposalsEvent"},
			{eventName: "hosts", dataType: "GrimmHostsPayload"},
			{eventName: "host_resources", dataType: "GrimmStreamHostResourcesEvent"},
			{eventName: "now", dataType: "GrimmStreamNowEvent"},
		},
	},
	{
		unionName: "GrimmWorkerSSEEvent",
		mapName:   "GrimmWorkerSSEEventMap",
		variants: []tsSSEVariant{
			{eventName: "worker", dataType: "GrimmWorker"},
			{eventName: "entries", dataType: "GrimmWorkerStreamEntriesEvent"},
		},
	},
	{
		unionName: "DevboxesSSEEvent",
		mapName:   "DevboxesSSEEventMap",
		variants: []tsSSEVariant{
			{eventName: "devboxes", dataType: "DevboxesPayload"},
		},
	},
}

var (
	rawMessageType = reflect.TypeFor[json.RawMessage]()
	byteSliceType  = reflect.TypeFor[[]byte]()
)

func generateAPITypesTS() ([]byte, error) {
	named := make(map[reflect.Type]string, len(apiTypeRegistry))
	for _, entry := range apiTypeRegistry {
		if entry.goType.Kind() != reflect.Struct {
			return nil, fmt.Errorf("apiTypeRegistry entry %s is %s, want struct", entry.tsName, entry.goType.Kind())
		}
		named[entry.goType] = entry.tsName
	}

	var buf bytes.Buffer
	buf.WriteString("// Code generated from Go structs in internal/web/api_types.go (and internal/grimm, internal/workflow).\n")
	buf.WriteString("// DO NOT EDIT. Regenerate with `make gen-web-types`.\n\n")
	buf.WriteString("import type {\n")
	buf.WriteString("  DevboxProposal,\n")
	buf.WriteString("  GrimmBusMessage,\n")
	buf.WriteString("  GrimmDirective,\n")
	buf.WriteString("  GrimmHostsPayload,\n")
	buf.WriteString("  GrimmLogEntry,\n")
	buf.WriteString("  GrimmQuotaCandidate,\n")
	buf.WriteString("  GrimmSession,\n")
	buf.WriteString("  GrimmThreadItem,\n")
	buf.WriteString("  GrimmWorker,\n")
	buf.WriteString("  GrimmWorkflowItem,\n")
	buf.WriteString("} from \"../grimm/types\";\n")

	for _, entry := range apiTypeRegistry {
		buf.WriteString("\nexport interface " + entry.tsName + " {\n")
		for i := range entry.goType.NumField() {
			f := entry.goType.Field(i)
			if !f.IsExported() {
				continue
			}
			jsonName, omitempty, skip := parseJSONTag(f)
			if skip {
				continue
			}
			tsType, err := goFieldToTSType(f, named)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", entry.tsName, f.Name, err)
			}
			opt := ""
			if omitempty || f.Type.Kind() == reflect.Pointer {
				opt = "?"
			}
			fmt.Fprintf(&buf, "  %s%s: %s;\n", jsonName, opt, tsType)
		}
		buf.WriteString("}\n")
	}

	for _, stream := range apiSSEStreams {
		buf.WriteString("\nexport interface " + stream.mapName + " {\n")
		for _, v := range stream.variants {
			fmt.Fprintf(&buf, "  %s: %s;\n", v.eventName, v.dataType)
		}
		buf.WriteString("}\n")

		buf.WriteString("\nexport type " + stream.unionName + " =\n")
		for i, v := range stream.variants {
			end := ""
			if i == len(stream.variants)-1 {
				end = ";"
			}
			fmt.Fprintf(&buf, "  | { type: %q; data: %s; lastEventId: string }%s\n", v.eventName, v.dataType, end)
		}
	}

	return buf.Bytes(), nil
}

func parseJSONTag(f reflect.StructField) (name string, omitempty, skip bool) {
	tag := f.Tag.Get("json")
	if tag == "-" {
		return "", false, true
	}
	parts := strings.Split(tag, ",")
	if parts[0] != "" {
		name = parts[0]
	} else {
		name = f.Name
	}
	for _, opt := range parts[1:] {
		if opt == "omitempty" || opt == "omitzero" {
			omitempty = true
		}
	}
	return name, omitempty, false
}

func goFieldToTSType(f reflect.StructField, named map[reflect.Type]string) (string, error) {
	if override := f.Tag.Get("tstype"); override != "" {
		return override, nil
	}
	return goTypeToTS(f.Type, named)
}

func goTypeToTS(t reflect.Type, named map[reflect.Type]string) (string, error) {
	if t == rawMessageType {
		return "unknown", nil
	}
	if t == byteSliceType {
		// encoding/json marshals/unmarshals []byte as base64-encoded strings.
		return "string", nil
	}
	if tsName, ok := named[t]; ok {
		return tsName, nil
	}
	// Every other reflect.Kind has no JSON form here and takes the default error.
	//exhaustive:ignore
	switch t.Kind() {
	case reflect.String:
		return "string", nil
	case reflect.Bool:
		return "boolean", nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return "number", nil
	case reflect.Pointer:
		inner, err := goTypeToTS(t.Elem(), named)
		if err != nil {
			return "", err
		}
		return inner + " | null", nil
	case reflect.Slice, reflect.Array:
		inner, err := goTypeToTS(t.Elem(), named)
		if err != nil {
			return "", err
		}
		if strings.Contains(inner, " | ") {
			return "(" + inner + ")[]", nil
		}
		return inner + "[]", nil
	case reflect.Interface:
		return "unknown", nil
	default:
		return "", fmt.Errorf("unsupported Go type %s (register it in apiTypeRegistry or add a tstype tag)", t)
	}
}
