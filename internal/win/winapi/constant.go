package winapi

const (
	WmClose = 0x10

	SwpNosize       = 0x0001
	SwpNomove       = 0x0002
	SwpNozorder     = 0x0004
	SwpNoactivate   = 0x0010
	SwpFramechanged = 0x0020
	SwpHidewindow   = 0x0080

	SwHide   = 0
	SwShowNA = 8

	WsChild              = 0x40000000
	DwmFrameWindowStyles = 0x00C40000
	WindowStateStyles    = 0x21000000

	WmUser     = 0x0400
	WmApp      = 0x8000
	PmNoremove = 0x0000

	WineventOutofcontext      = 0x0000
	EventSystemMovesizestart  = 0x000A
	EventSystemMovesizeend    = 0x000B
	EventObjectCreate         = 0x8000
	EventObjectDestroy        = 0x8001
	EventObjectShow           = 0x8002
	EventObjectHide           = 0x8003
	EventObjectLocationchange = 0x800B
	EventObjectNamechange     = 0x800C
	ObjidWindow               = 0

	MonitorDefaulttonearest = 0x00000002
	VkLbutton               = 0x01
	VkRbutton               = 0x02
	SmSwapbutton            = 23
)
