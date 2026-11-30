import { createBdd } from 'playwright-bdd'
import { expect } from '@playwright/test'
import { test } from '../fixtures/test.js'

const { Given, Then } = createBdd(test)

Given('the browser clock is set to {string}', async ({ page }, time) => {
  await page.clock.install({ time: new Date(time) })
})

Then('the Sippy logo has holiday decorations', async ({ page }) => {
  await expect(page.locator('.Sippy-logo-holiday-overlay')).toBeVisible()
})

Then('the Sippy logo has no holiday decorations', async ({ page }) => {
  await expect(page.locator('.Sippy-logo-holiday-overlay')).toHaveCount(0)
})
