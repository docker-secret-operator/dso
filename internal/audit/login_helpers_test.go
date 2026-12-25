//go:build unix

package audit

import "context"

// RecordLoginRejection and AuthorizeLogin admit and use one attempt, for tests about a single record.
func RecordLoginRejection(ctx context.Context) error {
	a, err := AdmitLogin()
	if err != nil {
		return err
	}
	defer a.Release()
	return a.Rejected(ctx)
}

func AuthorizeLogin(ctx context.Context, actor string) (*LoginPermit, error) {
	a, err := AdmitLogin()
	if err != nil {
		return nil, err
	}
	defer a.Release()
	return a.Authorize(ctx, actor)
}
