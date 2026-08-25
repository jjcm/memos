package v1

import (
	"bytes"
	"context"

	"github.com/pkg/errors"
	"google.golang.org/protobuf/encoding/protojson"

	v1pb "github.com/usememos/memos/proto/gen/api/v1"
)

// bootstrapSettingNames are the instance settings every client fetches before
// it can render anything. They are limited to settings that are readable
// without authentication (see acl_config.go), so inlining them into the public
// document leaks nothing.
var bootstrapSettingNames = []string{
	"instance/settings/GENERAL",
	"instance/settings/MEMO_RELATED",
}

// anonymousFeedRequest mirrors the request the client's public landing feed
// issues, so the inlined response can be matched against it and consumed in
// place of the network call. If the client's request shape drifts, the match
// fails and the client simply fetches as before.
func anonymousFeedRequest() *v1pb.ListMemosRequest {
	return &v1pb.ListMemosRequest{
		State:    v1pb.State_NORMAL,
		OrderBy:  "create_time desc",
		Filter:   `(visibility in ["PUBLIC"])`,
		PageSize: 16,
	}
}

// GetFrontendBootstrapJSON builds the boot-critical API data the SPA otherwise
// fetches in its first request wave, as a JSON document the frontend decodes
// with the same protobuf JSON schema the API uses. hasSession tells the client
// whether a refresh cookie accompanied the document request, letting a
// signed-out visitor skip the token-refresh round trip entirely.
func (s *APIV1Service) GetFrontendBootstrapJSON(ctx context.Context, hasSession bool) ([]byte, error) {
	profile, err := s.GetInstanceProfile(ctx, &v1pb.GetInstanceProfileRequest{})
	if err != nil {
		return nil, errors.Wrap(err, "failed to get instance profile")
	}
	// The profile's admin field is display metadata no boot path reads before
	// the first authenticated fetch; keep the inline payload lean.
	profile.Admin = nil

	settings := make([]*v1pb.InstanceSetting, 0, len(bootstrapSettingNames))
	for _, name := range bootstrapSettingNames {
		setting, err := s.getInstanceSettingByName(ctx, name, &instanceSettingCaller{loaded: true})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get instance setting %q", name)
		}
		settings = append(settings, setting)
	}

	marshaler := protojson.MarshalOptions{}
	var buf bytes.Buffer
	buf.WriteString(`{"profile":`)
	profileJSON, err := marshaler.Marshal(profile)
	if err != nil {
		return nil, errors.Wrap(err, "failed to marshal instance profile")
	}
	buf.Write(profileJSON)
	buf.WriteString(`,"settings":[`)
	for i, setting := range settings {
		if i > 0 {
			buf.WriteByte(',')
		}
		settingJSON, err := marshaler.Marshal(setting)
		if err != nil {
			return nil, errors.Wrap(err, "failed to marshal instance setting")
		}
		buf.Write(settingJSON)
	}
	buf.WriteString(`],"hasSession":`)
	if hasSession {
		buf.WriteString("true")
	} else {
		buf.WriteString("false")
	}

	// A signed-out visitor lands on the public feed, whose first page is fully
	// determined by instance state; inline it so the feed paints without a
	// fetch. Failure (for example a private instance) just omits the feed.
	if !hasSession {
		feedRequest := anonymousFeedRequest()
		if feedResponse, err := s.ListMemos(ctx, feedRequest); err == nil {
			requestJSON, requestErr := marshaler.Marshal(feedRequest)
			responseJSON, responseErr := marshaler.Marshal(feedResponse)
			if requestErr == nil && responseErr == nil {
				buf.WriteString(`,"feed":{"request":`)
				buf.Write(requestJSON)
				buf.WriteString(`,"response":`)
				buf.Write(responseJSON)
				buf.WriteByte('}')
			}
		}
	}

	buf.WriteByte('}')
	return buf.Bytes(), nil
}
