"use client";

import { createAuthClient } from "better-auth/react";

// Same origin as the page, so no baseURL: it follows nextdeploy.org, the
// workers.dev preview and localhost alike.
export const authClient = createAuthClient();
