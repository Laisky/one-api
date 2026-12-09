package controller

import (
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/dto"
	"github.com/Laisky/one-api/model"
)

// servedChannelResponse returns the boundary DTO an admin channel read serves:
// channel.ToResponse with the config in canonical form (model.Channel.CanonicalConfig),
// so the editors read each typed config field under its json name, holding the
// value the relay decodes, with a plain JSON parse. The stored row is not
// rewritten. Parameters: lg is the request-scoped logger and channel the row
// to serve. Returns: the DTO; when the canonical form cannot be produced it
// carries the stored text unchanged and the failure is logged.
func servedChannelResponse(lg glog.Logger, channel *model.Channel) dto.ChannelResponse {
	response := channel.ToResponse()
	if channel == nil {
		return response
	}
	canonical, err := channel.CanonicalConfig()
	if err != nil {
		if lg != nil {
			lg.Error("serve stored channel config without canonical form", append(channel.Ref().Zap(), zap.Error(err))...)
		}
		return response
	}
	response.Config = canonical
	return response
}
