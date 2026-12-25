package service

import (
	"context"

	"deskpilot/internal/models"
	"deskpilot/internal/repository"
)

// Backend adapters keep the HTTP layer decoupled from the concrete store.

func (s *Service) Ping(ctx context.Context) error { return s.Store.Ping(ctx) }

func (s *Service) ListMessages(ctx context.Context, status string, page, limit int) ([]models.Message, int, error) {
	return s.Store.ListMessages(ctx, status, page, limit)
}

func (s *Service) GetMessageDetail(ctx context.Context, id string) (models.MessageDetail, error) {
	return s.Store.GetMessageDetail(ctx, id)
}

func (s *Service) ComputeStats(ctx context.Context) (repository.Stats, error) {
	return s.Store.ComputeStats(ctx)
}
