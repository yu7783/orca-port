; Orca Port installer (Inno Setup 6). scripts/build.ps1 から呼ぶ。
; このファイルは UTF-8(BOM 付き)で保存すること。
#ifndef AppVersion
  #define AppVersion "0.1.0"
#endif
#ifndef StageDir
  #define StageDir "..\dist\stage"
#endif
#ifndef OutputDir
  #define OutputDir "..\dist"
#endif

[Setup]
AppId={{6F0B3D52-8C1E-4A7D-9B34-2E5A1C7F90D4}
AppName=Orca Port
AppVersion={#AppVersion}
AppVerName=Orca Port {#AppVersion}
AppPublisher=Orca Series Project
VersionInfoVersion={#AppVersion}
DefaultDirName={localappdata}\Programs\Orca Port
DefaultGroupName=Orca Port
DisableProgramGroupPage=yes
PrivilegesRequired=lowest
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
MinVersion=10.0
OutputDir={#OutputDir}
OutputBaseFilename=OrcaPort-Setup-{#AppVersion}-win-x64
#ifdef IconFile
SetupIconFile={#IconFile}
#endif
UninstallDisplayIcon={app}\orcaport-tray.exe
WizardStyle=modern
Compression=lzma2/max
SolidCompression=yes
ChangesEnvironment=yes
ShowLanguageDialog=auto

[Languages]
Name: "japanese"; MessagesFile: "compiler:Languages\Japanese.isl"; InfoBeforeFile: "notice-ja.txt"
Name: "english"; MessagesFile: "compiler:Default.isl"; InfoBeforeFile: "notice-en.txt"

[CustomMessages]
japanese.AutoStart=PC起動時に Orca Port を開始する
english.AutoStart=Start Orca Port when I sign in
japanese.AddPath=orcaport コマンドを PATH に追加する
english.AddPath=Add the orcaport command to PATH
japanese.StillRunning=動作中の Orca Port を終了できませんでした。通知領域のアイコンから「終了」を選んで、もう一度お試しください。
english.StillRunning=Orca Port is still running. Choose Quit from its notification area icon and try again.
japanese.DeleteData=設定、仕事の記録、保存したAPIキー、取得した llama-server も削除しますか?%n%n「いいえ」を選ぶと残ります。%n%1
english.DeleteData=Also delete settings, job records, saved API keys and the downloaded llama-server?%n%nChoose No to keep them.%n%1

[Tasks]
Name: "autostart"; Description: "{cm:AutoStart}"; Flags: unchecked
Name: "addpath"; Description: "{cm:AddPath}"; Flags: unchecked

[Files]
Source: "{#StageDir}\*"; DestDir: "{app}"; Flags: ignoreversion recursesubdirs createallsubdirs

[Icons]
Name: "{group}\Orca Port"; Filename: "{app}\orcaport-tray.exe"; WorkingDir: "{app}"
Name: "{group}\{cm:UninstallProgram,Orca Port}"; Filename: "{uninstallexe}"

[Registry]
; 値の名前と形は、通知領域のメニュー「PC起動時に開始」と同じ
Root: HKCU; Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueType: string; ValueName: "OrcaPort"; ValueData: """{app}\orcaport-tray.exe"" -autostart"; Tasks: autostart
Root: HKCU; Subkey: "Environment"; ValueType: expandsz; ValueName: "Path"; ValueData: "{olddata};{app}"; Tasks: addpath; Check: NeedsAddPath

[Run]
Filename: "{app}\orcaport-tray.exe"; Description: "{cm:LaunchProgram,Orca Port}"; Flags: nowait postinstall skipifsilent

[UninstallDelete]
Type: files; Name: "{app}\orcaport.exe.old"
Type: files; Name: "{app}\orcaport-tray.exe.old"

[Code]
const
  EnvKey = 'Environment';
  RunKey = 'Software\Microsoft\Windows\CurrentVersion\Run';

function NeedsAddPath: Boolean;
var
  Path: String;
begin
  if not RegQueryStringValue(HKCU, EnvKey, 'Path', Path) then
    Path := '';
  Result := Pos(';' + Lowercase(ExpandConstant('{app}')) + ';', ';' + Lowercase(Path) + ';') = 0;
end;

procedure RemoveFromPath;
var
  Path, Entry: String;
  P: Integer;
begin
  if not RegQueryStringValue(HKCU, EnvKey, 'Path', Path) then
    exit;
  Entry := ';' + ExpandConstant('{app}');
  Path := ';' + Path;
  P := Pos(Lowercase(Entry) + ';', Lowercase(Path) + ';');
  if P = 0 then
    exit;
  Delete(Path, P, Length(Entry));
  Delete(Path, 1, 1);
  RegWriteExpandStringValue(HKCU, EnvKey, 'Path', Path);
end;

{ 見張り役に終了を頼む。本体と llama-server も止まってから戻る。 }
function StopRunning: Boolean;
var
  Exe: String;
  Code: Integer;
begin
  Result := True;
  Exe := ExpandConstant('{app}\orcaport-tray.exe');
  if FileExists(Exe) then
    Result := Exec(Exe, '-quit', '', SW_HIDE, ewWaitUntilTerminated, Code) and (Code = 0);
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
begin
  Result := '';
  if not StopRunning then
    Result := CustomMessage('StillRunning');
end;

function InitializeUninstall: Boolean;
begin
  Result := StopRunning;
  if not Result then
    SuppressibleMsgBox(CustomMessage('StillRunning'), mbError, MB_OK, IDOK);
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
var
  Data: String;
begin
  if CurUninstallStep <> usPostUninstall then
    exit;
  RegDeleteValue(HKCU, RunKey, 'OrcaPort');
  RemoveFromPath;
  Data := ExpandConstant('{localappdata}\OrcaPort');
  { 既定は「残す」。サイレントの削除でも残す }
  if DirExists(Data) then
    if SuppressibleMsgBox(FmtMessage(CustomMessage('DeleteData'), [Data]), mbConfirmation,
      MB_YESNO or MB_DEFBUTTON2, IDNO) = IDYES then
      DelTree(Data, True, True, True);
end;
