package catalogue

import (
	"context"
	"strings"

	"github.com/ppxb/miyabi/internal/database"
)

const javDBSessionKey = "javdb.category_session"

type categoryAccountClient interface {
	ExchangeLogin(context.Context, string, string) (string, error)
	SetCategorySession(string)
}

type savedJavDBSession struct {
	Username string `json:"username"`
	Token    string `json:"token"`
}

func (s *Service) restoreJavDBSession(ctx context.Context) error {
	v, _, err := database.LoadSetting[savedJavDBSession](ctx, s.database, javDBSessionKey)
	if err != nil {
		return err
	}
	s.accountClient.SetCategorySession(v.Token)
	if v.Token != "" {
		s.accountName = v.Username
	}
	return nil
}

func (s *Service) JavDBAccountName() string {
	s.accountMu.Lock()
	defer s.accountMu.Unlock()
	return s.accountName
}

func (s *Service) LoginJavDB(ctx context.Context, user, password string) error {
	s.accountMu.Lock()
	defer s.accountMu.Unlock()
	token, err := s.accountClient.ExchangeLogin(ctx, user, password)
	if err != nil {
		return err
	}
	return s.saveJavDBSession(ctx, savedJavDBSession{Username: strings.TrimSpace(user), Token: token})
}

func (s *Service) LogoutJavDB(ctx context.Context) error {
	s.accountMu.Lock()
	defer s.accountMu.Unlock()
	return s.saveJavDBSession(ctx, savedJavDBSession{})
}

func (s *Service) saveJavDBSession(ctx context.Context, v savedJavDBSession) error {
	if err := database.SaveSetting(ctx, s.database, javDBSessionKey, v); err != nil {
		return err
	}
	s.accountClient.SetCategorySession(v.Token)
	s.accountName = v.Username
	s.tags.reset()
	s.lists.reset()
	return nil
}
