import { fromJson, type JsonValue } from "@bufbuild/protobuf";
import {
  type InstanceProfile,
  InstanceProfileSchema,
  type InstanceSetting,
  InstanceSettingSchema,
} from "@/types/proto/api/v1/instance_service_pb";

// Boot-critical API data the server inlines into the document (see the
// frontend router), so the first render does not wait on a fetch wave for
// values the server already had when it sent the page.
interface BootstrapPayload {
  profile?: JsonValue;
  settings?: JsonValue[];
  hasSession?: boolean;
}

interface InstanceBootstrap {
  profile: InstanceProfile;
  settings: InstanceSetting[];
}

declare global {
  interface Window {
    __MEMOS_BOOTSTRAP__?: BootstrapPayload;
  }
}

const readPayload = (): BootstrapPayload | undefined => {
  const payload = window.__MEMOS_BOOTSTRAP__;
  return payload && typeof payload === "object" ? payload : undefined;
};

/**
 * Returns the inlined instance profile and settings, at most once. The data
 * describes the moment the document was served, so later re-initializations
 * (sign-in, sign-out) must fetch fresh state instead.
 */
export const takeInstanceBootstrap = (): InstanceBootstrap | undefined => {
  const payload = readPayload();
  if (!payload?.profile || !Array.isArray(payload.settings)) {
    return undefined;
  }
  try {
    const profile = fromJson(InstanceProfileSchema, payload.profile, { ignoreUnknownFields: true });
    const settings = payload.settings.map((setting) => fromJson(InstanceSettingSchema, setting, { ignoreUnknownFields: true }));
    return { profile, settings };
  } catch {
    return undefined;
  } finally {
    delete payload.profile;
    delete payload.settings;
  }
};

/**
 * Whether the document request carried a session cookie. `false` lets a
 * signed-out visitor skip the token-refresh round trip; `undefined` (payload
 * absent) keeps the normal refresh flow.
 */
export const bootstrapHasSession = (): boolean | undefined => {
  return readPayload()?.hasSession;
};
