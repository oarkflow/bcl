"use strict";
Object.defineProperty(exports, "__esModule", { value: true });
exports.activate = activate;
exports.deactivate = deactivate;
const fs = require("fs");
const path = require("path");
const child_process_1 = require("child_process");
const vscode = require("vscode");
const node_1 = require("vscode-languageclient/node");
let client;
let output;
function bundledBinary(context, name) {
    const exe = process.platform === "win32" ? `${name}.exe` : name;
    const candidate = context.asAbsolutePath(path.join("bin", `${process.platform}-${process.arch}`, exe));
    return fs.existsSync(candidate) ? candidate : "";
}
function resolveBinary(context, setting, name) {
    const configured = vscode.workspace
        .getConfiguration("bcl")
        .get(setting, "")
        .trim();
    if (configured) {
        return configured;
    }
    return bundledBinary(context, name) || name;
}
async function startServer(context) {
    const server = resolveBinary(context, "serverPath", "bcl-lsp");
    const serverOptions = {
        command: server,
        args: ["--stdio"],
        transport: node_1.TransportKind.stdio,
    };
    const clientOptions = {
        documentSelector: [{ scheme: "file", language: "bcl" }],
        synchronize: {
            fileEvents: vscode.workspace.createFileSystemWatcher("**/*.{bcl,schema}"),
        },
        outputChannel: output,
    };
    client = new node_1.LanguageClient("bcl", "BCL Language Server", serverOptions, clientOptions);
    await client.start();
}
function runCLI(context, args) {
    const editor = vscode.window.activeTextEditor;
    if (!editor || editor.document.languageId !== "bcl") {
        void vscode.window.showWarningMessage("BCL: open a BCL file first.");
        return;
    }
    const file = editor.document.uri.fsPath;
    const cli = resolveBinary(context, "cliPath", "bcl");
    output?.show(true);
    output?.appendLine(`$ ${cli} ${args.join(" ")} ${file}`);
    (0, child_process_1.execFile)(cli, [...args, file], { cwd: path.dirname(file) }, (err, stdout, stderr) => {
        if (stdout) {
            output?.append(stdout);
        }
        if (stderr) {
            output?.append(stderr);
        }
        if (err) {
            output?.appendLine(`BCL: command failed (${err.message})`);
        }
        else {
            output?.appendLine("BCL: OK");
        }
    });
}
async function activate(context) {
    output = vscode.window.createOutputChannel("BCL");
    context.subscriptions.push(output, vscode.commands.registerCommand("bcl.check", () => runCLI(context, ["check"])), vscode.commands.registerCommand("bcl.formatCheck", () => runCLI(context, ["fmt", "--check"])), vscode.commands.registerCommand("bcl.restartServer", async () => {
        if (client) {
            await client.stop();
            client = undefined;
        }
        await startServer(context);
    }));
    await startServer(context);
}
async function deactivate() {
    if (client) {
        await client.stop();
        client = undefined;
    }
}
//# sourceMappingURL=extension.js.map