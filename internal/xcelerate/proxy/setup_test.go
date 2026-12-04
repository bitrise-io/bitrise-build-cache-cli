// nolint: gochecknoglobals
package proxy_test

import (
	"testing"

	utilsMocks "github.com/bitrise-io/go-utils/v2/mocks"
	"github.com/stretchr/testify/mock"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/testhome"
)

var mockLogger = stubLogger(&utilsMocks.Logger{})

// stubLogger accepts every call the proxy makes. Expectations registered on l before it take precedence.
func stubLogger(l *utilsMocks.Logger) *utilsMocks.Logger {
	l.On("Infof", mock.Anything, mock.Anything, mock.Anything).Return()
	l.On("TDebugf", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	l.On("TDebugf", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	l.On("TDebugf", mock.Anything, mock.Anything).Return()
	l.On("TDebugf", mock.Anything).Return()
	l.On("TErrorf", mock.Anything, mock.Anything).Return()
	l.On("TInfof", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	l.On("TInfof", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	l.On("TInfof", mock.Anything, mock.Anything, mock.Anything).Return()
	l.On("TInfof", mock.Anything, mock.Anything).Return()
	l.On("TInfof", mock.Anything).Return()
	l.On("TWarnf", mock.Anything, mock.Anything, mock.Anything).Return()

	return l
}

func TestMain(m *testing.M) {
	testhome.Main(m)
}
