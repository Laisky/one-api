package controller

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

func TestGetModelsDisplayTypeSafeRegionalTariff(t *testing.T) {
	for _, tc := range []struct {
		name, base, config string
		price              float64
		local              map[string]model.ModelConfigLocal
	}{
		{name: "global", base: "https://api.typesafe.ai", price: .042},
		{name: "regional", base: "https://api.us.typesafe.ai", price: .0462},
		{name: "override", base: "https://api.typesafe.ai", config: `{"endpoint_urls":{"systemone":"https://api.us.typesafe.ai/v1/systemone"}}`, price: .0462},
		{name: "operator", base: "https://api.us.typesafe.ai", price: .11, local: map[string]model.ModelConfigLocal{"jev-latest": {Ratio: .11 * ratio.MilliTokensUsd}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupModelsDisplayTestEnv(t)
			group := fmt.Sprintf("typesafe-regional-%d", time.Now().UnixNano())
			ch := &model.Channel{Name: tc.name, Type: channeltype.TypeSafe, Models: "jev-latest", Group: group, Status: model.ChannelStatusEnabled, BaseURL: &tc.base, Config: tc.config}
			if tc.local != nil {
				require.NoError(t, ch.SetModelPriceConfigs(tc.local))
			}
			require.NoError(t, model.DB.Create(ch).Error)
			user := &model.User{Username: "ts-region", Password: "fixture", Group: group, Status: model.UserStatusEnabled}
			require.NoError(t, model.DB.Create(user).Error)
			require.NoError(t, model.DB.Create(&model.Ability{Group: group, Model: "jev-latest", ChannelId: ch.Id, Enabled: true}).Error)
			for _, userID := range []int{0, user.Id} {
				data := fetchModelsDisplay(t, userID, "keyword=jev-latest").Data
				key := channeltype.IdToName(channeltype.TypeSafe) + ":" + tc.name
				require.Contains(t, data, key)
				cfg := data[key].Models["jev-latest"]
				require.InDelta(t, tc.price, cfg.InputPrice, 1e-12)
				require.Zero(t, cfg.OutputPrice)
			}
		})
	}
}
