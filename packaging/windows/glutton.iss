; Glutton's Windows installer (Inno Setup 6.3 or newer).
; Built by packaging/windows/build.sh, which passes:
;   /DAppVersion=2.5.0 /DArch=x64|arm64 /DSourceDir=<folder with Glutton.exe> /DOutputDir=<dist> /DHomepage=<url>
;
; Installs for the current user only (no administrator prompt), like most modern apps:
; %LocalAppData%\Programs\Glutton, a Start menu entry, and an entry in Settings > Apps with an
; uninstaller. Someone who prefers can choose "install for all users" on the first page.

#ifndef AppVersion
  #define AppVersion "0.0.0"
#endif
#ifndef Arch
  #define Arch "x64"
#endif
#ifndef SourceDir
  #define SourceDir "..\..\build\windows-amd64\Glutton"
#endif
#ifndef OutputDir
  #define OutputDir "..\..\dist"
#endif
#ifndef Homepage
  #define Homepage "https://github.com/"
#endif
#if Arch == "arm64"
  #define ArchAllowed "arm64"
  #define ArchName "ARM64"
#else
  #define ArchAllowed "x64compatible"
  #define ArchName "x64"
#endif

[Setup]
; AppId identifies Glutton to Windows across versions, so upgrades replace the old one. Never change it.
AppId={{E2274EF3-C275-4B36-ABB3-1C8B8FEAE5A0}
AppName=Glutton
AppVersion={#AppVersion}
AppVerName=Glutton {#AppVersion}
AppPublisher=Glutton
AppPublisherURL={#Homepage}
AppSupportURL={#Homepage}/issues
AppUpdatesURL={#Homepage}/releases
AppCopyright=MIT License, the Glutton authors
VersionInfoVersion={#AppVersion}
VersionInfoCompany=Glutton
VersionInfoDescription=Glutton Setup
VersionInfoProductName=Glutton
VersionInfoProductVersion={#AppVersion}

DefaultDirName={autopf}\Glutton
DisableProgramGroupPage=yes
DisableDirPage=auto
PrivilegesRequired=lowest
PrivilegesRequiredOverridesAllowed=dialog
ArchitecturesAllowed={#ArchAllowed}
ArchitecturesInstallIn64BitMode={#ArchAllowed}
MinVersion=10.0

LicenseFile=..\..\LICENSE
SetupIconFile=glutton.ico
UninstallDisplayIcon={app}\Glutton.exe
UninstallDisplayName=Glutton
WizardStyle=modern
WizardImageFile=wizard-164.bmp,wizard-410.bmp
WizardSmallImageFile=wizard-small-55.bmp,wizard-small-138.bmp
WizardImageStretch=yes

; Close a running Glutton before replacing it, and offer to restart it afterwards.
CloseApplications=yes
RestartApplications=yes

Compression=lzma2/max
SolidCompression=yes
OutputDir={#OutputDir}
OutputBaseFilename=Glutton-{#AppVersion}-Windows-{#ArchName}-Setup

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Messages]
WelcomeLabel2=This will install Glutton {#AppVersion}, a download manager for web links, YouTube videos and torrents.%n%nIt installs for you only, needs no administrator rights, and can be removed from Settings > Apps at any time.

[Tasks]
Name: "desktopicon"; Description: "{cm:CreateDesktopIcon}"; GroupDescription: "{cm:AdditionalIcons}"; Flags: unchecked

[Files]
Source: "{#SourceDir}\Glutton.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\glutton-cli.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\README.txt"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\LICENSE.txt"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{autoprograms}\Glutton"; Filename: "{app}\Glutton.exe"; Comment: "Download links, YouTube videos and torrents"
Name: "{autodesktop}\Glutton"; Filename: "{app}\Glutton.exe"; Tasks: desktopicon

[Run]
Filename: "{app}\Glutton.exe"; Description: "{cm:LaunchProgram,Glutton}"; Flags: nowait postinstall skipifsilent

[Code]
// On uninstall, offer to remove Glutton's own data too. The default is to keep it, and
// downloaded files are never touched.
procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
begin
  if (CurUninstallStep = usPostUninstall) and not UninstallSilent() then
  begin
    if MsgBox('Also remove Glutton''s settings, download list and YouTube components?' + #13#10#13#10 +
              'Files you downloaded are not affected.', mbConfirmation, MB_YESNO or MB_DEFBUTTON2) = IDYES then
    begin
      DelTree(ExpandConstant('{userappdata}\Glutton'), True, True, True);
      DelTree(ExpandConstant('{localappdata}\Glutton'), True, True, True);
    end;
  end;
end;
