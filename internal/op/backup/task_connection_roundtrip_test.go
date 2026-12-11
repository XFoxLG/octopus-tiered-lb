package backup

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/lingyuins/octopus/internal/db"
	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

func TestTaskImageConnectionAndProbeEvidenceBackupRoundTrip(t *testing.T) {
	for _, transport := range []string{"existing", model.EndpointTransportSub2APIImageTasks} {
		t.Run(transport, func(t *testing.T) { taskImageConnectionBackupRoundTrip(t, transport) })
	}
}

func taskImageConnectionBackupRoundTrip(t *testing.T, transport string) {
	source := initBackupTestDB(t, "tasks-source.db")
	if err := db.InitLogDB("", "", false); err != nil {
		t.Fatal(err)
	}
	if err := source.AutoMigrate(&model.ChannelProbeRun{}, &model.ChannelProbeResult{}); err != nil {
		t.Fatal(err)
	}
	config := &model.ConnectionConfig{
		Version:   model.ConnectionConfigVersionMedia,
		Selection: "configured",
		Catalog:   model.ModelCatalog{Format: "openai", EndpointID: "lupi-images", URL: "https://image.fixture.example/v1/models"},
		Endpoints: []model.ChannelEndpoint{
			{ID: "task-chat", Protocol: "chat", URL: "https://fixture.example/v1", URLMode: "base", Auth: "bearer", ForwardMode: "convert", Transport: "catie_tasks", TaskAPIURL: "https://fixture.example/v1/openai/tasks", Headers: []model.CustomHeader{{HeaderKey: "X-Fixture", HeaderValue: "preserved"}}},
			{ID: "chat-replay", Protocol: "chat", URL: "https://fixture.example/v1", URLMode: "base", Auth: "bearer", ForwardMode: "convert", BackgroundReplay: true},
			{ID: "lupi-images", Protocol: "image_generation", URL: "https://image.fixture.example", URLMode: "base", Auth: "bearer", Transport: model.EndpointTransportLupiImageTasks},
			{ID: "pipi-edits", Protocol: "image_edit", URL: "https://pipi.fixture.example", URLMode: "base", Auth: "bearer", Transport: model.EndpointTransportPipiImageTasks},
		},
	}
	if transport == model.EndpointTransportSub2APIImageTasks {
		for i := 2; i < len(config.Endpoints); i++ {
			config.Endpoints[i].Transport = transport
			config.Endpoints[i].URL = "https://sub2api.fixture.example/proxy/v1"
		}
	}
	if err := config.Validate(); err != nil {
		t.Fatalf("connection config invalid before backup: %v", err)
	}
	ch := model.Channel{ID: 8, Name: "synthetic-tasks", Type: outbound.OutboundTypeOpenAIChat, ConnectionConfig: config}
	if err := source.Create(&ch).Error; err != nil {
		t.Fatal(err)
	}
	run := model.ChannelProbeRun{ID: 31, ChannelID: 8, ModelName: "full-prefixed-model"}
	if err := source.Create(&run).Error; err != nil {
		t.Fatal(err)
	}
	task := &model.RelayTaskDiagnostics{Transport: model.EndpointTransportLupiImageTasks, TaskID: "lupi-task-123", SubmissionState: "accepted", Status: "success", Done: true, PollCount: 2, CancelState: "not_requested", DeadlineAt: 1801000}
	if transport == model.EndpointTransportSub2APIImageTasks {
		task.Transport = transport
		task.Status = "completed"
		task.CancelState = "unsupported"
		task.HTTPStatus = 200
		task.RetryAfterMS = 3000
	}
	evidence := &model.ChannelProbeEvidence{Source: "draft", Transport: model.EndpointTransportLupiImageTasks, EndpointID: "lupi-images", Protocol: "image_generation", Model: "image-1", KeyID: 61, TerminalObserved: true, GenerationState: "completed", Network: &model.RelayNetworkDiagnostics{TimingSource: "image_task_submission", PreparationAt: 1000, DispatchAt: 1001, ResponseHeadersAt: 1002, FirstBodyByteAt: 1050}, Task: task}
	probe := model.ChannelProbeResult{ID: 32, RunID: 31, ChannelID: 8, ModelName: "full-prefixed-model", Kind: model.ProbeKindCapability, Item: model.ProbeItemStreaming, Verdict: model.ProbeVerdictPass, Evidence: evidence}
	if err := source.Create(&probe).Error; err != nil {
		t.Fatal(err)
	}
	entry := model.RelayLog{ID: 91, Diagnostics: &model.RelayDiagnostics{
		Version: model.RelayDiagnosticsVersion, SelectedAttempt: 1, Task: evidence.Task, Network: evidence.Network, Probe: evidence,
		Attempts: []model.RelayAttemptDiagnostics{{Attempt: 1, EndpointID: "chat-replay", BackgroundReplayCount: 1, Task: task}},
	}}
	if err := source.Create(&entry).Error; err != nil {
		t.Fatal(err)
	}
	dump, err := ExportAll(context.Background(), true, false)
	if err != nil {
		t.Fatal(err)
	}
	if dump.Version != dbDumpVersion {
		t.Fatalf("backup version = %d, want %d", dump.Version, dbDumpVersion)
	}
	if len(dump.RelayLogs) != 1 || dump.RelayLogs[0].ID != entry.ID {
		t.Fatalf("exported log diagnostics missing: %+v", dump.RelayLogs)
	}
	raw, err := json.Marshal(dump)
	if err != nil {
		t.Fatal(err)
	}
	var restored model.DBDump
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{model.ImportModeIncremental, model.ImportModeFull} {
		t.Run(mode, func(t *testing.T) {
			target := backupReliabilityTarget(t, "tasks-target.db")
			if err := target.AutoMigrate(&model.ChannelProbeRun{}, &model.ChannelProbeResult{}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if _, err := ImportWithModeToDB(context.Background(), target, &restored, mode); err != nil {
					t.Fatal(err)
				}
			}
			var ch model.Channel
			var probe model.ChannelProbeResult
			var log model.RelayLog
			if err := target.First(&ch, 8).Error; err != nil {
				t.Fatal(err)
			}
			if err := target.First(&probe, 32).Error; err != nil {
				t.Fatal(err)
			}
			if err := target.First(&log, 91).Error; err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(ch.ConnectionConfig, config) || !reflect.DeepEqual(probe.Evidence, evidence) || !reflect.DeepEqual(log.Diagnostics, entry.Diagnostics) {
				t.Fatalf("configuration/observations changed: %+v %+v %+v", ch.ConnectionConfig, probe.Evidence, log.Diagnostics)
			}
			for _, row := range []any{&model.Channel{}, &model.ChannelProbeResult{}, &model.RelayLog{}} {
				var count int64
				target.Model(row).Count(&count)
				if count != 1 {
					t.Fatalf("%T count=%d", row, count)
				}
			}
		})
	}
}
