package transport

import (
	"context"
	"time"
	"unicode/utf8"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	schedules "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/schedule"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/schedule"
)

// ScheduleHandler binds the signed-in customer's schedule settings.
type ScheduleHandler struct {
	service *schedules.Service
}

func NewScheduleHandler(service *schedules.Service) *ScheduleHandler {
	return &ScheduleHandler{service: service}
}

func (h *ScheduleHandler) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if reg == nil {
		return
	}
	sd := v1.File_memoh_agentsession_v1_schedule_proto.Services().ByName("AgentScheduleService")
	reg.MountRouter(router, sd, func(srv *connect.Server) {
		agentsessionv1connect.RegisterAgentScheduleServiceHandler(srv, h)
	})
}

func (h *ScheduleHandler) ListSchedules(ctx context.Context, req *v1.ListSchedulesRequest) (*v1.ListSchedulesResponse, error) {
	if _, err := chatActor(ctx); err != nil {
		return nil, err
	}
	setNoStore(ctx)
	page, err := h.service.MySchedules(ctx, req.GetPageSize(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	resp := &v1.ListSchedulesResponse{NextPageToken: page.NextPageToken, PrevPageToken: page.PrevPageToken}
	for _, entry := range page.Items {
		row := toSchedule(entry.Item)
		row.ConversationPreview = entry.Preview
		resp.Items = append(resp.Items, row)
	}
	return resp, nil
}

func (h *ScheduleHandler) ChangeSchedule(ctx context.Context, req *v1.ChangeScheduleRequest) (*v1.ChangeScheduleResponse, error) {
	if _, err := chatActor(ctx); err != nil {
		return nil, err
	}
	setNoStore(ctx)
	conversation, err := scheduleUUID("conversation_id", req.GetConversationId())
	if err != nil {
		return nil, err
	}
	request, err := scheduleUUID("request_id", req.GetRequestId())
	if err != nil {
		return nil, err
	}
	change, err := decodeScheduleChange(req)
	if err != nil {
		return nil, err
	}
	if change.Description != nil && utf8.RuneCountInString(*change.Description) > 160 {
		return nil, turncontrol.Invalid("description", apperr.ViolationInvalidFormat, "description exceeds 160 characters")
	}
	if change.Message != nil && utf8.RuneCountInString(*change.Message) > 16000 {
		return nil, turncontrol.Invalid("message", apperr.ViolationInvalidFormat, "message exceeds 16000 characters")
	}
	item, err := h.service.ChangeSchedule(ctx, conversation, request, change)
	if err != nil {
		return nil, err
	}
	return &v1.ChangeScheduleResponse{Schedule: toSchedule(item)}, nil
}

func scheduleUUID(field, raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil() {
		return uuid.Nil(), turncontrol.Invalid(field, apperr.ViolationInvalidFormat, "expected a nonzero UUID")
	}
	return id, nil
}

func decodeScheduleChange(req *v1.ChangeScheduleRequest) (domain.ScheduleChange, error) {
	var change domain.ScheduleChange
	var id string
	switch a := req.GetAction().(type) {
	case *v1.ChangeScheduleRequest_Create:
		change = domain.ScheduleChange{
			Action: domain.ScheduleCreate, Description: new(a.Create.GetDescription()),
			Message: new(a.Create.GetMessage()), Trigger: decodeTrigger(a.Create.GetTrigger()),
		}
		return change, nil
	case *v1.ChangeScheduleRequest_Update:
		if a.Update == nil {
			return change, turncontrol.Invalid("update", apperr.ViolationRequired, "missing update")
		}
		id = a.Update.GetScheduleId()
		change = domain.ScheduleChange{
			Action: domain.ScheduleUpdate, Enabled: a.Update.Enabled, Description: a.Update.Description,
			Message: a.Update.Message, Trigger: decodeTrigger(a.Update.GetTrigger()),
		}
	case *v1.ChangeScheduleRequest_DeleteScheduleId:
		change.Action, id = domain.ScheduleDelete, a.DeleteScheduleId
	default:
		return change, turncontrol.Invalid("action", apperr.ViolationRequired, "missing schedule action")
	}
	var err error
	change.ID, err = scheduleUUID("schedule_id", id)
	return change, err
}

func decodeTrigger(t *v1.ScheduleTrigger) *schedule.Trigger {
	if t == nil {
		return nil
	}
	out := &schedule.Trigger{At: t.GetAt(), Cron: t.GetCron()}
	if delay, ok := t.GetRule().(*v1.ScheduleTrigger_DelaySeconds); ok {
		out.DelaySeconds = &delay.DelaySeconds
	}
	return out
}

func toSchedule(item domain.Schedule) *v1.ConversationSchedule {
	out := &v1.ConversationSchedule{
		ScheduleId: item.ID.String(), ConversationId: item.ConversationID.String(),
		Description: item.Description, Message: item.Message, CreatedAt: timestamppb.New(item.CreatedAt),
		Trigger: &v1.ScheduleTrigger{},
	}
	if item.Time.Cron != "" {
		out.Trigger.Rule = &v1.ScheduleTrigger_Cron{Cron: item.Time.Cron}
	} else {
		out.Trigger.Rule = &v1.ScheduleTrigger_At{At: item.Time.At.Format(time.RFC3339Nano)}
	}
	if !item.Paused() {
		out.NextTriggerAt = timestamppb.New(item.Time.TriggerAt)
	}
	return out
}
