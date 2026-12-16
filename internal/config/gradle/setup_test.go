//nolint:gochecknoglobals
package gradleconfig

import (
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/bitrise-io/go-utils/v2/mocks"
	"github.com/stretchr/testify/mock"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/testhome"
)

func TestMain(m *testing.M) {
	testhome.Main(m)
}

func newSilentGradleTestLogger() log.Logger {
	m := &mocks.Logger{}
	m.On("Infof", mock.Anything).Return()
	m.On("Infof", mock.Anything, mock.Anything).Return()
	m.On("Infof", mock.Anything, mock.Anything, mock.Anything).Return()
	m.On("Infof", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	m.On("Debugf", mock.Anything).Return()
	m.On("Debugf", mock.Anything, mock.Anything).Return()
	m.On("Debugf", mock.Anything, mock.Anything, mock.Anything).Return()
	m.On("Debugf", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	m.On("Errorf", mock.Anything).Return()
	m.On("Errorf", mock.Anything, mock.Anything).Return()
	m.On("Warnf", mock.Anything).Return()
	m.On("Warnf", mock.Anything, mock.Anything).Return()
	m.On("TInfof", mock.Anything).Return()
	m.On("TInfof", mock.Anything, mock.Anything).Return()
	m.On("TInfof", mock.Anything, mock.Anything, mock.Anything).Return()
	m.On("TDonef", mock.Anything).Return()
	m.On("TDonef", mock.Anything, mock.Anything).Return()

	return m
}
