package trading

import (
	"gioui.org/widget"

	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// startupField is an empty field for the startup password.
func startupField(th *cryptomaterial.Theme) cryptomaterial.Editor {
	e := th.EditorPassword(new(widget.Editor), values.String(values.StrStartupPassword))
	e.Editor.SingleLine = true
	return e
}

// emptyStartup puts a new field in place of the password's: one whose text is
// only cleared gives it back on an undo. The old one is emptied with it.
func emptyStartup(th *cryptomaterial.Theme, e *cryptomaterial.Editor) {
	focused := e.IsFocused()
	*e.Editor = widget.Editor{}
	*e = startupField(th)
	if focused {
		e.SetFocus()
	}
}
