import { buildTools } from "./lib/tools.mjs";
import { startService } from "./service.mjs";

export default {
  id: "smashmem",
  server: async (_input, options = {}) => {
    startService(options);
    return {
      tool: buildTools(options),
    };
  },
};
