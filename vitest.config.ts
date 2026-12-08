import { defineConfig } from "vitest/config";

export default defineConfig({
  test: {
    include: ["{server,web/src,scripts}/**/*.test.ts"],
    environment: "node",
    coverage: { enabled: false },
  },
});
