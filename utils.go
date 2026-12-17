package tjo

import (
	"regexp"
	"runtime"
	"time"
)

func (g *Tjo) LoadTime(start time.Time) {
	elapsed := time.Since(start)

	pc, _, _, _ := runtime.Caller(1)
	funcObj := runtime.FuncForPC(pc)
	funcName := regexp.MustCompile(`\.(.*)$`).ReplaceAllString(funcObj.Name(), "$1")

	if g.Logging != nil && g.Logging.Logger != nil {
		g.Logging.Logger.Info("load time", map[string]interface{}{
			"func":     funcName,
			"duration": elapsed.String(),
		})
	}
}
