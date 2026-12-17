package service

import (
	"context"

	"go.pabu.dev/gamesync/internal/dbx"
	"go.pabu.dev/packer"
)

const tokenLen = 33

type ContextKey int

const (
	CkUser ContextKey = iota
	CkRolePerms
	CkRepoID
	CkBranch
	CkSnapshot
)

type Service struct {
	db      *dbx.DB
	pkgr    *packer.Packager
	o       ServiceOpts
}
type ServiceOpts struct {
	DefaultRoleID int32
}

func NewService(db *dbx.DB, pkgr *packer.Packager, opts ServiceOpts) *Service {
	return &Service{
		db:      db,
		pkgr:    pkgr,
		o:       opts,
	}
}
func (s *Service) GetHealth(ctx context.Context) error {
	return nil
}
