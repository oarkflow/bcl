import * as fs from "fs";
import * as path from "path";
import { execFile } from "child_process";
import * as vscode from "vscode";
import {
  LanguageClient,
  LanguageClientOptions,
  ServerOptions,
  TransportKind,
} from "vscode-languageclient/node";

let client: LanguageClient | undefined;
let output: vscode.OutputChannel | undefined;

function bundledBinary(context: vscode.ExtensionContext, name: string): string {
  const exe = process.platform === "win32" ? `${name}.exe` : name;
  const candidate = context.asAbsolutePath(
    path.join("bin", `${process.platform}-${process.arch}`, exe),
  );
  return fs.existsSync(candidate) ? candidate : "";
}

function resolveBinary(
  context: vscode.ExtensionContext,
  setting: string,
  name: string,
): string {
  const configured = vscode.workspace
    .getConfiguration("bcl")
    .get<string>(setting, "")
    .trim();
  if (configured) {
    return configured;
  }
  return bundledBinary(context, name) || name;
}

async function startServer(context: vscode.ExtensionContext): Promise<void> {
  const server = resolveBinary(context, "serverPath", "bcl-lsp");
  const serverOptions: ServerOptions = {
    command: server,
    args: ["--stdio"],
    transport: TransportKind.stdio,
  };
  const clientOptions: LanguageClientOptions = {
    documentSelector: [{ scheme: "file", language: "bcl" }],
    synchronize: {
      fileEvents: vscode.workspace.createFileSystemWatcher("**/*.{bcl,schema}"),
    },
    outputChannel: output,
  };
  client = new LanguageClient("bcl", "BCL Language Server", serverOptions, clientOptions);
  await client.start();
}

function runCLI(context: vscode.ExtensionContext, args: string[]): void {
  const editor = vscode.window.activeTextEditor;
  if (!editor || editor.document.languageId !== "bcl") {
    void vscode.window.showWarningMessage("BCL: open a BCL file first.");
    return;
  }
  const file = editor.document.uri.fsPath;
  const cli = resolveBinary(context, "cliPath", "bcl");
  output?.show(true);
  output?.appendLine(`$ ${cli} ${args.join(" ")} ${file}`);
  execFile(cli, [...args, file], { cwd: path.dirname(file) }, (err, stdout, stderr) => {
    if (stdout) {
      output?.append(stdout);
    }
    if (stderr) {
      output?.append(stderr);
    }
    if (err) {
      output?.appendLine(`BCL: command failed (${err.message})`);
    } else {
      output?.appendLine("BCL: OK");
    }
  });
}

export async function activate(context: vscode.ExtensionContext): Promise<void> {
  output = vscode.window.createOutputChannel("BCL");
  context.subscriptions.push(
    output,
    vscode.commands.registerCommand("bcl.check", () => runCLI(context, ["check"])),
    vscode.commands.registerCommand("bcl.formatCheck", () =>
      runCLI(context, ["fmt", "--check"]),
    ),
    vscode.commands.registerCommand("bcl.restartServer", async () => {
      if (client) {
        await client.stop();
        client = undefined;
      }
      await startServer(context);
    }),
  );
  await startServer(context);
}

export async function deactivate(): Promise<void> {
  if (client) {
    await client.stop();
    client = undefined;
  }
}
