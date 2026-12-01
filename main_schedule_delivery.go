package main

import (
	"context"
	"database/sql"
	"log"
	"net/http"

	"github.com/daybeam/vortex/core"
	"github.com/daybeam/vortex/pkg/api"
	"github.com/daybeam/vortex/store"
)

func wireScheduleDelivery(ctx context.Context, sm *core.ScheduleManager, db *sql.DB, tr store.TaskRegistry) {
	if db != nil {
		sm.SetDeliveryOutbox(store.NewSQLiteChatOutbox(db))
		sm.SetTaskRegistry(tr)
		sm.SetRunHistoryStore(store.NewSQLiteScheduleRunHistoryBackend(db))
		recovered, err := sm.RecoverScheduleDeliveries(ctx)
		if err != nil {
			log.Printf("WARN: startup recovery of schedule deliveries failed: %v", err)
		} else if recovered > 0 {
			log.Printf("recovered %d schedule delivery outbox rows from terminal tasks", recovered)
		}
	}
}

func registerScheduleRoutes(mux *http.ServeMux, h *api.APIHandler) {
	mux.HandleFunc("/api/schedules/inbox", h.ScheduleInboxHandler)
	mux.HandleFunc("/api/schedules/history", h.ScheduleHistoryHandler)
	mux.HandleFunc("/api/schedules", h.SchedulesHandler)
	mux.HandleFunc("/api/schedules/create", h.ScheduleCreateHandler)
	mux.HandleFunc("/api/schedules/pause", h.SchedulePauseHandler)
	mux.HandleFunc("/api/schedules/delete", h.ScheduleDeleteHandler)
	mux.HandleFunc("/api/schedules/update", h.ScheduleUpdateHandler)
	mux.HandleFunc("/api/schedules/run", h.ScheduleRunNowHandler)
}
