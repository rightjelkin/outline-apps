/*
 * Copyright 2026 The Outline Authors
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

import type {MdFilledTextField} from '@material/web/textfield/filled-text-field.js';
import {fixture, html, nextFrame} from '@open-wc/testing';

import './index';
import {SplitTunnelingView} from './index';

const APPS = [
  {packageName: 'example.delta', label: 'Delta App'},
  {packageName: 'example.alpha', label: 'Alpha App'},
  {packageName: 'example.charlie', label: 'Charlie App'},
  {packageName: 'example.bravo', label: 'Bravo App'},
];

describe('SplitTunnelingView app order', () => {
  let view: SplitTunnelingView;
  let previousCordova: PropertyDescriptor | undefined;
  let exec: jasmine.Spy;

  beforeEach(async () => {
    previousCordova = Object.getOwnPropertyDescriptor(globalThis, 'cordova');
    exec = jasmine
      .createSpy('cordova.exec')
      .and.callFake(
        (
          success: (value?: string) => void,
          _error: unknown,
          _plugin: string,
          action: string
        ) => {
          success(
            action === 'getInstalledApps' ? JSON.stringify(APPS) : undefined
          );
        }
      );
    Object.defineProperty(globalThis, 'cordova', {
      configurable: true,
      value: {exec},
    });
    view = await fixture(html`
      <split-tunneling-view
        .initialSelectedApps=${['example.delta', 'example.bravo']}
      ></split-tunneling-view>
    `);
    await nextFrame();
  });

  afterEach(() => {
    view.remove();
    if (previousCordova) {
      Object.defineProperty(globalThis, 'cordova', previousCordova);
    } else {
      Reflect.deleteProperty(globalThis, 'cordova');
    }
  });

  function labels() {
    return [...view.shadowRoot!.querySelectorAll('.app-label')].map(el =>
      el.textContent!.trim()
    );
  }

  async function search(query: string) {
    const field = view.shadowRoot!.querySelector<MdFilledTextField>(
      'md-filled-text-field'
    )!;
    field.value = query;
    field.dispatchEvent(new Event('input'));
    await view.updateComplete;
  }

  it('puts selected apps first and keeps each group alphabetical', () => {
    expect(labels()).toEqual([
      'Bravo App',
      'Delta App',
      'Alpha App',
      'Charlie App',
    ]);
  });

  it('keeps search results alphabetical and restores selected-first order when cleared', async () => {
    await search('App');
    expect(labels()).toEqual([
      'Alpha App',
      'Bravo App',
      'Charlie App',
      'Delta App',
    ]);
    await search('example.br');
    expect(labels()).toEqual(['Bravo App']);
    await search('');
    expect(labels()).toEqual([
      'Bravo App',
      'Delta App',
      'Alpha App',
      'Charlie App',
    ]);
  });

  it('moves a deselected app back to its alphabetical position and saves the selection', async () => {
    const saved = new Promise<CustomEvent>(resolve => {
      view.addEventListener(
        'AllowedAppsChanged',
        event => resolve(event as CustomEvent),
        {once: true}
      );
    });
    view.shadowRoot!.querySelector<HTMLElement>('md-list-item')!.click();
    await view.updateComplete;
    expect(labels()).toEqual([
      'Delta App',
      'Alpha App',
      'Bravo App',
      'Charlie App',
    ]);
    expect((await saved).detail.packages).toEqual(['example.delta']);
    expect(exec).toHaveBeenCalledWith(
      jasmine.any(Function),
      jasmine.any(Function),
      'OutlinePlugin',
      'setAllowedApps',
      [['example.delta']]
    );
  });
});
