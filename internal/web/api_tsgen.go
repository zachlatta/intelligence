package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/needshistory"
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
	{tsName: "BotChatOpeningReport", goType: reflect.TypeFor[botChatOpeningReport]()},
	{tsName: "PageErrorReport", goType: reflect.TypeFor[pageErrorReport]()},
	{tsName: "PageProbe", goType: reflect.TypeFor[pageProbeIn]()},
	{tsName: "PageLoadReport", goType: reflect.TypeFor[pageLoadReport]()},
	{tsName: "ResolveLoginIncidentRequest", goType: reflect.TypeFor[resolveLoginIncidentRequest]()},
	{tsName: "PushSubscriptionKeys", goType: reflect.TypeFor[pushSubscriptionKeys]()},
	{tsName: "SavePushSubscriptionRequest", goType: reflect.TypeFor[savePushSubscriptionRequest]()},
	{tsName: "SavePushSubscriptionResponse", goType: reflect.TypeFor[savePushSubscriptionResponse]()},

	// Workflow proposal & run APIs
	{tsName: "WorkflowLaunchSecretSubmission", goType: reflect.TypeFor[workflow.LaunchSecretSubmission]()},
	{tsName: "WorkflowSecretSubmission", goType: reflect.TypeFor[workflow.SecretSubmission]()},
	{tsName: "DecideProposalRequest", goType: reflect.TypeFor[decideProposalRequest]()},
	{tsName: "DecideProposalResponse", goType: reflect.TypeFor[decideProposalResponse]()},
	{tsName: "ApproveProposalsBatchRequest", goType: reflect.TypeFor[approveProposalsBatchRequest]()},
	{tsName: "ApproveProposalsBatchResult", goType: reflect.TypeFor[approveProposalsBatchResult]()},
	{tsName: "ApproveProposalsBatchResponse", goType: reflect.TypeFor[approveProposalsBatchResponse]()},
	{tsName: "RejectProposalsBatchRequest", goType: reflect.TypeFor[rejectProposalsBatchRequest]()},
	{tsName: "RejectProposalsBatchResult", goType: reflect.TypeFor[rejectProposalsBatchResult]()},
	{tsName: "RejectProposalsBatchResponse", goType: reflect.TypeFor[rejectProposalsBatchResponse]()},
	{tsName: "ReplyToRunRequest", goType: reflect.TypeFor[replyToRunRequest]()},
	{tsName: "BulkReplyRequest", goType: reflect.TypeFor[bulkReplyRequest]()},
	{tsName: "BulkReplyItem", goType: reflect.TypeFor[bulkReplyItem]()},
	{tsName: "BulkReplyResult", goType: reflect.TypeFor[bulkReplyResult]()},
	{tsName: "BulkReplyResponse", goType: reflect.TypeFor[bulkReplyResponse]()},
	{tsName: "SubmitRunSecretsRequest", goType: reflect.TypeFor[submitRunSecretsRequest]()},

	// The run page's stream (GET /api/workflow-runs/{id}/stream)
	{tsName: "RunStreamRun", goType: reflect.TypeFor[runStreamRun]()},
	{tsName: "RunStreamAgent", goType: reflect.TypeFor[runStreamAgent]()},
	{tsName: "RunStreamAgents", goType: reflect.TypeFor[runStreamAgents]()},
	{tsName: "RunStreamEvent", goType: reflect.TypeFor[runStreamEvent]()},
	{tsName: "RunStreamBlock", goType: reflect.TypeFor[runStreamBlock]()},
	{tsName: "RunStreamBlocks", goType: reflect.TypeFor[runStreamBlocks]()},

	// Bots (internal/bot; README, Bots) and the bot page's stream (GET /api/bots/{id}/stream)
	{tsName: "BotQuietHours", goType: reflect.TypeFor[bot.QuietHours]()},
	{tsName: "BotSpec", goType: reflect.TypeFor[bot.Spec]()},
	{tsName: "BotPatch", goType: reflect.TypeFor[bot.Patch]()},
	{tsName: "Bot", goType: reflect.TypeFor[bot.Bot]()},
	{tsName: "BotThread", goType: reflect.TypeFor[bot.Thread]()},
	{tsName: "BotMessage", goType: reflect.TypeFor[bot.Message]()},
	{tsName: "BotFile", goType: reflect.TypeFor[bot.File]()},
	{tsName: "BotRoutineSpec", goType: reflect.TypeFor[bot.RoutineSpec]()},
	{tsName: "BotRoutine", goType: reflect.TypeFor[bot.Routine]()},
	{tsName: "BotThreadRequest", goType: reflect.TypeFor[botThreadRequest]()},
	{tsName: "BotMessageRequest", goType: reflect.TypeFor[botMessageRequest]()},
	{tsName: "BotUnarchiveRequest", goType: reflect.TypeFor[botUnarchiveRequest]()},
	{tsName: "BotUnarchived", goType: reflect.TypeFor[bot.Unarchived]()},
	{tsName: "BotFileRequest", goType: reflect.TypeFor[botFileRequest]()},
	{tsName: "BotOwnerRules", goType: reflect.TypeFor[bot.OwnerRules]()},
	{tsName: "BotOwnerRulesRequest", goType: reflect.TypeFor[botOwnerRulesRequest]()},
	{tsName: "BotAlertKey", goType: reflect.TypeFor[bot.AlertKey]()},
	{tsName: "CreateBotAlertKeyRequest", goType: reflect.TypeFor[createBotAlertKeyRequest]()},
	{tsName: "RevokeBotAlertKeyResponse", goType: reflect.TypeFor[revokeBotAlertKeyResponse]()},
	{tsName: "BotOwnerProfileRevertRequest", goType: reflect.TypeFor[botOwnerProfileRevertRequest]()},
	{tsName: "BotRunResponse", goType: reflect.TypeFor[botRunResponse]()},
	{tsName: "BotReflectResponse", goType: reflect.TypeFor[botReflectResponse]()},
	{tsName: "BotGateTestRequest", goType: reflect.TypeFor[botGateTestRequest]()},
	{tsName: "BotGateTest", goType: reflect.TypeFor[bot.GateTest]()},
	{tsName: "BotReadResponse", goType: reflect.TypeFor[botReadResponse]()},
	{tsName: "BotRosterRow", goType: reflect.TypeFor[botRosterRow]()},
	{tsName: "BotWaitingGoal", goType: reflect.TypeFor[botWaitingGoal]()},
	{tsName: "BotStreamBeat", goType: reflect.TypeFor[botStreamBeat]()},
	{tsName: "BotRoster", goType: reflect.TypeFor[botRoster]()},
	{tsName: "CommsChannel", goType: reflect.TypeFor[bot.Channel]()},
	{tsName: "CommsTopic", goType: reflect.TypeFor[bot.Topic]()},
	{tsName: "CommsRef", goType: reflect.TypeFor[bot.Ref]()},
	{tsName: "CommsReaction", goType: reflect.TypeFor[bot.Reaction]()},
	{tsName: "CommsWake", goType: reflect.TypeFor[bot.Wake]()},
	{tsName: "CommsMessage", goType: reflect.TypeFor[commsMessage]()},
	{tsName: "CommsCheckedRef", goType: reflect.TypeFor[commsRef]()},
	{tsName: "CommsMessageProposal", goType: reflect.TypeFor[bot.MessageProposal]()},
	{tsName: "CommsOverview", goType: reflect.TypeFor[commsOverview]()},
	{tsName: "CommsThread", goType: reflect.TypeFor[commsThread]()},
	{tsName: "CommsPostRequest", goType: reflect.TypeFor[commsPostRequest]()},
	{tsName: "CommsPosted", goType: reflect.TypeFor[commsPosted]()},
	{tsName: "NeedsYouBotChange", goType: reflect.TypeFor[needsYouBotChange]()},
	{tsName: "NeedsYouBotMember", goType: reflect.TypeFor[needsYouBotMember]()},
	{tsName: "NeedsYouBotUpdate", goType: reflect.TypeFor[needsYouBotUpdate]()},
	{tsName: "ShownCard", goType: reflect.TypeFor[needshistory.Card]()},
	{tsName: "NeedsShownRequest", goType: reflect.TypeFor[needsShownRequest]()},
	{tsName: "NeedsYouRow", goType: reflect.TypeFor[needsYouRow]()},
	{tsName: "BotGroupResult", goType: reflect.TypeFor[botGroupResult]()},
	{tsName: "NeedsYou", goType: reflect.TypeFor[needsYou]()},
	{tsName: "BotsNextPreset", goType: reflect.TypeFor[botsNextPreset]()},
	{tsName: "BotsNextBoot", goType: reflect.TypeFor[botsNextBoot]()},
	{tsName: "BotStreamState", goType: reflect.TypeFor[botStreamState]()},
	{tsName: "BotStreamPost", goType: reflect.TypeFor[botStreamPost]()},
	{tsName: "BotStreamRef", goType: reflect.TypeFor[botStreamRef]()},
	{tsName: "BotStreamPostRequest", goType: reflect.TypeFor[botStreamPostRequest]()},
	{tsName: "BotStreamBackground", goType: reflect.TypeFor[botStreamBackground]()},
	{tsName: "BotStreamGoal", goType: reflect.TypeFor[botStreamGoal]()},
	{tsName: "BotGoal", goType: reflect.TypeFor[bot.Goal]()},
	{tsName: "BotStreamCard", goType: reflect.TypeFor[botStreamCard]()},
	{tsName: "BotStreamMessage", goType: reflect.TypeFor[botStreamMessage]()},
	{tsName: "BotStreamMessageCards", goType: reflect.TypeFor[botStreamMessageCards]()},
	{tsName: "BotStreamHistory", goType: reflect.TypeFor[botStreamHistory]()},
	{tsName: "BotStreamKept", goType: reflect.TypeFor[botStreamKept]()},
	{tsName: "BotStreamTurn", goType: reflect.TypeFor[botStreamTurn]()},
	{tsName: "BotStreamTurns", goType: reflect.TypeFor[botStreamTurns]()},
	{tsName: "BotStreamStart", goType: reflect.TypeFor[botStreamStart]()},
	{tsName: "BotStreamStarts", goType: reflect.TypeFor[botStreamStarts]()},
	{tsName: "BotStreamActivity", goType: reflect.TypeFor[botStreamActivity]()},
	{tsName: "BotStreamRemoved", goType: reflect.TypeFor[botStreamRemoved]()},
	{tsName: "BotStreamStop", goType: reflect.TypeFor[botStreamStop]()},
	{tsName: "BotStreamStops", goType: reflect.TypeFor[botStreamStops]()},
	{tsName: "BotWaitingEditRequest", goType: reflect.TypeFor[botWaitingEditRequest]()},
	{tsName: "BotWaitingRefusal", goType: reflect.TypeFor[botWaitingRefusal]()},
	{tsName: "BotStreamStep", goType: reflect.TypeFor[botStreamStep]()},
	{tsName: "BotStreamWork", goType: reflect.TypeFor[botStreamWork]()},
	{tsName: "BotStreamDid", goType: reflect.TypeFor[botStreamDid]()},

	// Burst devbox proposal & management APIs
	{tsName: "DevboxRepoSpec", goType: reflect.TypeFor[devbox.RepoSpec]()},
	{tsName: "DevboxReadinessCheck", goType: reflect.TypeFor[hostclient.ReadinessCheck]()},
	{tsName: "DevboxReadinessReport", goType: reflect.TypeFor[hostclient.ReadinessReport]()},
	{tsName: "ProposeDevboxRequest", goType: reflect.TypeFor[proposeDevboxRequest]()},
	{tsName: "ProposeDevboxResponse", goType: reflect.TypeFor[proposeDevboxResponse]()},
	{tsName: "DevboxQuoteOverrides", goType: reflect.TypeFor[devbox.QuoteOverrides]()},
	{tsName: "DevboxQuoteRequest", goType: reflect.TypeFor[devbox.QuoteRequest]()},
	{tsName: "DevboxProposeDefaults", goType: reflect.TypeFor[devboxProposeDefaults]()},
	{tsName: "SaveDevboxSpendLimitRequest", goType: reflect.TypeFor[saveDevboxSpendLimitRequest]()},
	{tsName: "DevboxSpendLimits", goType: reflect.TypeFor[devbox.SpendLimits]()},
	{tsName: "DevboxLargeRaise", goType: reflect.TypeFor[devboxLargeRaise]()},
	{tsName: "RemoveFromQueueRequest", goType: reflect.TypeFor[removeFromQueueRequest]()},
	{tsName: "StopQueueRequest", goType: reflect.TypeFor[stopQueueRequest]()},
	{tsName: "SwitchMergingRequest", goType: reflect.TypeFor[switchMergingRequest]()},
	{tsName: "RemoveMergeRequest", goType: reflect.TypeFor[removeMergeRequest]()},
	{tsName: "QueueSettingsChange", goType: reflect.TypeFor[workflow.QueueSettingsChange]()},
	{tsName: "GateReviewsSetting", goType: reflect.TypeFor[gateReviewsSetting]()},
	{tsName: "SaveDevboxMaxActiveRequest", goType: reflect.TypeFor[saveDevboxMaxActiveRequest]()},
	{tsName: "DevboxLargeActiveRaise", goType: reflect.TypeFor[devboxLargeActiveRaise]()},
	{tsName: "ApproveDevboxProposalRequest", goType: reflect.TypeFor[approveDevboxProposalRequest]()},
	{tsName: "ApproveDevboxProposalResponse", goType: reflect.TypeFor[approveDevboxProposalResponse]()},
	{tsName: "AllowDevboxWorkRequest", goType: reflect.TypeFor[allowDevboxWorkRequest]()},
	{tsName: "AddDevboxRepoRequest", goType: reflect.TypeFor[addDevboxRepoRequest]()},
	{tsName: "AddDevboxRepoResponse", goType: reflect.TypeFor[addDevboxRepoResponse]()},
	{tsName: "VerifyDevboxResponse", goType: reflect.TypeFor[verifyDevboxResponse]()},
	{tsName: "EndDevboxResponse", goType: reflect.TypeFor[endDevboxResponse]()},

	// Devbox monitoring (/hosts#devboxes): GET /api/devboxes and its stream
	{tsName: "DevboxesPayload", goType: reflect.TypeFor[devboxesPayload]()},
	{tsName: "DevboxSpec", goType: reflect.TypeFor[devbox.Spec]()},
	{tsName: "DevboxProposalView", goType: reflect.TypeFor[devboxProposalView]()},
	{tsName: "DevboxView", goType: reflect.TypeFor[devboxView]()},
	{tsName: "DevboxEventView", goType: reflect.TypeFor[devboxEventView]()},
	{tsName: "DevboxRunView", goType: reflect.TypeFor[devboxRunView]()},
}

var apiSSEStreams = []tsSSEStreamSpec{
	{
		unionName: "BotSSEEvent",
		mapName:   "BotSSEEventMap",
		variants: []tsSSEVariant{
			{eventName: "bot", dataType: "BotStreamState"},
			{eventName: "turns", dataType: "BotStreamTurns"},
			{eventName: "starts", dataType: "BotStreamStarts"},
			{eventName: "history", dataType: "BotStreamHistory"},
			{eventName: "kept", dataType: "BotStreamKept"},
			{eventName: "message", dataType: "BotStreamMessage"},
			{eventName: "edited", dataType: "BotStreamMessage"},
			{eventName: "removed", dataType: "BotStreamRemoved"},
			{eventName: "stops", dataType: "BotStreamStops"},
			{eventName: "cards", dataType: "BotStreamMessageCards"},
			{eventName: "activity", dataType: "BotStreamActivity"},
			{eventName: "work", dataType: "BotStreamDid"},
			{eventName: "ready", dataType: "BotStreamState"},
		},
	},
	{
		unionName: "BotRosterSSEEvent",
		mapName:   "BotRosterSSEEventMap",
		variants: []tsSSEVariant{
			{eventName: "roster", dataType: "BotRoster"},
			{eventName: "needs", dataType: "NeedsYou"},
			{eventName: "ready", dataType: "BotStreamBeat"},
			{eventName: "ping", dataType: "BotStreamBeat"},
		},
	},
	{
		unionName: "CommsSSEEvent",
		mapName:   "CommsSSEEventMap",
		variants: []tsSSEVariant{
			{eventName: "overview", dataType: "CommsOverview"},
			{eventName: "topic", dataType: "CommsThread"},
			{eventName: "ready", dataType: "BotStreamBeat"},
			{eventName: "ping", dataType: "BotStreamBeat"},
		},
	},
	{
		unionName: "RunSSEEvent",
		mapName:   "RunSSEEventMap",
		variants: []tsSSEVariant{
			{eventName: "run", dataType: "RunStreamRun"},
			{eventName: "agents", dataType: "RunStreamAgents"},
			{eventName: "run_event", dataType: "RunStreamEvent"},
			{eventName: "blocks", dataType: "RunStreamBlocks"},
			{eventName: "ready", dataType: "RunStreamRun"},
			{eventName: "done", dataType: "RunStreamRun"},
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
	buf.WriteString("// Code generated from Go structs in internal/web/api_types.go (and internal/workflow).\n")
	buf.WriteString("// DO NOT EDIT. Regenerate with `make gen-web-types`.\n\n")

	for _, entry := range apiTypeRegistry {
		buf.WriteString("\nexport interface " + entry.tsName + " {\n")
		for i := range entry.goType.NumField() {
			f := entry.goType.Field(i)
			if !f.IsExported() {
				continue
			}
			jsonName, omitempty, skip := parseJSONTag(f)
			if skip || f.Tag.Get("tstype") == "-" { // "-": taken only to be refused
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
