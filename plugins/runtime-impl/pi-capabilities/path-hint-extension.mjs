export function createPathHintExtension(getHint) {
	if (typeof getHint !== "function") throw new TypeError("getHint must be a function");
	return (pi) => {
		pi.on("tool_result", async (event) => {
			if (event.isError || (event.toolName !== "write" && event.toolName !== "edit")) return;
			const target = event.input.path;
			if (typeof target !== "string") return;
			const hint = await getHint(target);
			if (!hint) return;
			return {
				content: [...event.content, { type: "text", text: hint }],
				...(event.structuredContent === undefined ? {} : { structuredContent: event.structuredContent }),
			};
		});
	};
}
