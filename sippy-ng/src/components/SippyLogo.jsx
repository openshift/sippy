import './SippyLogo.css'
import fifaLogo from '../sippy-fifa.svg'
import holidayDecorations from '../sippy-holiday-decorations.svg'
import logo from '../sippy.svg'
import Popover from '@mui/material/Popover'
import React from 'react'
import Typography from '@mui/material/Typography'

export function isFifaWorldCup() {
  const now = new Date()
  const start = new Date(2026, 5, 11)
  const end = new Date(2026, 6, 20)
  return now >= start && now < end
}

export function isHolidaySeason(now = new Date()) {
  const start = new Date(now.getFullYear(), 11, 1)
  const end = new Date(now.getFullYear() + 1, 0, 1)
  return now >= start && now < end
}

export default function SippyLogo() {
  const [anchorEl, setAnchorEl] = React.useState(null)
  const isFifa = isFifaWorldCup()
  const isHoliday = !isFifa && isHolidaySeason()

  const handlePopoverOpen = (event) => {
    setAnchorEl(event.currentTarget)
  }

  const handlePopoverClose = () => {
    setAnchorEl(null)
  }

  const open = Boolean(anchorEl)

  return (
    <div align="center">
      <Typography
        aria-owns={open ? 'mouse-over-popover' : undefined}
        aria-haspopup="true"
        onMouseEnter={handlePopoverOpen}
        onMouseLeave={handlePopoverClose}
      >
        <span className="Sippy-logo-container">
          <img
            className="Sippy-logo"
            src={isFifa ? fifaLogo : logo}
            alt="CIPI (Continuous Integration Private Investigator) aka Sippy."
          />
          {isHoliday && (
            <img
              className="Sippy-logo-holiday-overlay"
              src={holidayDecorations}
              alt=""
              aria-hidden="true"
            />
          )}
        </span>
      </Typography>
      <Popover
        id="mouse-over-popover"
        sx={{ pointerEvents: 'none' }}
        slotProps={{ paper: { sx: { p: 1 } } }}
        open={open}
        anchorEl={anchorEl}
        anchorOrigin={{
          vertical: 'top',
          horizontal: 'right',
        }}
        transformOrigin={{
          vertical: 'bottom',
          horizontal: 'right',
        }}
        onClose={handlePopoverClose}
        disableRestoreFocus
        disableScrollLock
      >
        <Typography>
          {isFifa && (
            <>
              GOOOAL! I&apos;m Sippy, celebrating
              <br />
              the 2026 FIFA World Cup! &#9917;
            </>
          )}
          {isHoliday && (
            <>
              Happy holidays! I&apos;m Sippy, celebrating
              <br />
              the season! &#10052;
            </>
          )}
          {!isFifa && !isHoliday && (
            <>
              Hi, I&apos;m Sippy! The Continuous Integration
              <br />
              Private Investigator (CIPI).
            </>
          )}
        </Typography>
      </Popover>
    </div>
  )
}
